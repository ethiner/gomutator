# Model of the reuse of previous results

`CacheReuse.tla` is a TLA+ model of how a run reuses the previous results of a mutant from a cache directory
that several processes share: `internal/cache.SegmentStore`, and `chooseEntry` and `openDoubts` in
`internal/runner`. TLC, the model checker of TLA+, tries every order in which a few runs, the process that
combines segments, the removal of old results and a second, read-only directory (the seed) can take their
steps, and checks two properties in every state that can be reached.

The model describes the code at commit `ba502b3498000a5594b4159ec2227ff9e95e1cf8` (`sync` in `checks.json`).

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
the code taken out (`Break`) or changes to the code tried out (`Fix`), and what TLC has to find: no error, or
one invariant violated by a counterexample of a given length. The command fails if any check finds something
else, so it notices a model that has started to fail, a model that no longer fails where it has to, and a
finding that is gone. `go test ./tools/modelcheck` checks, without Java, that `checks.json` fits the files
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
| `HeldBack`, `Merge` | `heldBack`, `mergeEntries` (`segment.go`) |
| `EntriesOf` | `candidates` (`segment.go`), `EntriesOf` (`internal/cache/doubt.go`) |
| `History`, `Condense`, `HiddenDoubts` | `history`, `condense`, `hiddenDoubts` (`doubt.go`) |
| `Supersedes`, `Verified`, `Settles`, `Unsettled`, `Doubtful` | `CandidateEntry.supersedes`, `Entry.verified`, `CandidateEntry.Settles`, `Entry.unsettled`, `CandidateEntry.Doubtful` (`doubt.go`) |
| `ChooseEntry`, `OpenDoubts` | `chooseEntry`, `openDoubts` (`internal/runner/candidates.go`) |
| `Listed`, `Before` | `SegmentStore.list`, `newestFirst` (`segment.go`) |
| `GapOf`, `Covers` | `gapOf`, `gap.covers` (`segment.go`) |
| `Stage1`, `LookUpStage1` | `chooseStage1`, `SegmentStore.Current` (`segment.go`), `reuseAll` (`internal/runner/pkgrun.go`), called from `Run` (`internal/runner/runner.go`) |
| `Stage2`, `LookUpStage2` | `chooseStage2`, `SegmentStore.loadStage2`, `SegmentStore.Candidates` (`segment.go`), then `chooseEntry` and `markUnchecked(openDoubts(...))` (`pkgrun.go`, `internal/runner/contention.go`) |
| `LookUpStage2Fails` | `SegmentStore.load` returns `complete = false`, so `loadStage2` returns nothing (`segment.go`) |
| `Evaluated`: `"Sq"`, `"Sp"`, `"U"` | a pass with nothing else running (`Update.QuietTests`), a plain pass, and a pass that stays Unchecked (`evaluator.recheck`, `internal/runner/evaluate.go`; `internal/runner/snapshot.go`) |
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
- Combining is one step that reads, one that creates the new segment, and one for each old segment that is
  deleted. Removing is one step that creates the cutFile, and one for each segment that is deleted.

### Bounds

| Configuration | Runs | At the same time | Package hashes | Also | States (distinct) |
| --- | --- | --- | --- | --- | --- |
| `writers.cfg` | 3, in any order | 2 | 2 | the clock stands still | 282,601 (136,717) |
| `sequence.cfg` | 4 | 1 | 2 | runs that save other mutants only | 190,059 (123,799) |
| `tidy.cfg` | 3 | 1 | 2 | combining once, removing once | 783,233 (265,007) |
| `compact.cfg` | 3, in any order | 2 | 2 | combining once, no Timeout | 581,611 (267,685) |
| `seed.cfg` | 3 | 1 | 2 | one segment in the seed, a clock that goes on | finding 4; 237,749 (153,869) with its fix |
| `seed-cut.cfg` | 2 | 1 | 2 | one segment in the seed, removing once, a clock that goes on | 116,107 (51,059) |
| `gap.cfg` | 3 | 1 | 3 | lookups that read one segment of other hashes, one segment in the seed | 903,556 (570,511) |
| `chart.cfg` | 2 | 1 | 1 | small enough to draw | 33 (27) |
| `rewritten.cfg` | 4 | 1 | 2, one with another version of the test | | finding 1; 69,239 (51,281) with its fix |
| `gives-up.cfg` | 3 | 1 | 2 | a stage 2 lookup that can give up | finding 2; 6,969 (4,629) with its fix |
| `gap-seed.cfg` | 3 | 1 | 3 | as `gap.cfg`, with a clock that goes on, no Timeout | finding 3; 516,286 (333,517) with its fix and that of finding 4 |
| `deep-writers.cfg` (`-deep`) | 4, in any order | 2 | 2 | the clock stands still | 26,333,721 (14,946,449) |
| `cut.cfg` (`-deep`) | 3, in any order | 2 | 2 | removing once | 3,062,719 (1,326,595) |
| `deep-compact.cfg` (`-deep`) | 3, in any order | 2 | 2 | combining once | 1,067,167 (487,111) |
| `deep-tidy.cfg` (`-deep`) | 4 | 1 | 2 | combining twice, removing once | 50,646,327 (15,121,945) |
| `deep-seed.cfg` (`-deep`) | 3 | 2 | 2 | one segment in the seed, combining once, a clock that goes on, with the fix of finding 4 | 23,477,867 (10,370,429) |
| `deep-fixed.cfg` (`-deep`) | 3 | 1 | 3, one with another version of the test | everything above at once, with the four fixes | 87,344,810 (27,598,672) |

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
| `Doubtful` | `chooseEntry` does not ask `Doubtful` | `rewritten.cfg` with the fix of finding 1 | `ReuseSound` | 11 |
| `CondenseDoubts` | `combine` does not keep the doubts of the entries that were replaced | `tidy.cfg` | `SaveSound` | 12 |
| `CompactOrder` | `compact` deletes the old segments before it creates the new one | `tidy.cfg` | `ReuseSound` | 9 |
| `CutByHash` | results are removed one package hash at a time, whatever their age, and not from the oldest on | `tidy.cfg` | `ReuseSound` | 10 |
| `SeedRule` | a newer entry of the seed supersedes an entry of the store's own directory | `seed.cfg` with the fix of finding 4 | `ReuseSound` | 5 |
| `CutDoneSeed` | `cutIsDone` does not look at the seed | `seed-cut.cfg` | `ReuseSound` | 8 |
| `Stage1Gap` | `Current` uses a Survived that is in the gap of `chooseStage1` | `gap.cfg` | `ReuseSound` | 8 |
| `Stage2Gap` | `loadStage2` does not leave out what is in the gap | `gap.cfg` | `ReuseSound` | 6 |
| `CarryGap` | `unseenDoubts` does not return the doubts in the gap of the last lookup | `gap.cfg` | `SaveSound` | 8 |

`Doubtful` needs two versions of the test to fail: with one version, the other conditions of `chooseEntry`
already keep the run from an entry that `Doubtful` would reject. Only `rewritten.cfg` has two versions, and it
fails because of finding 1 unless the fix of that is on. In the same way, `seed.cfg` fails because of finding 4
unless the fix of that is on.

Two guards are in the model, but taking them out does not make it fail, so the model would not notice if
the code lost them:

- The conditions of `chooseEntry` that the newest entry is not a doubt and that the valid entries do not
  disagree. With one mutant and one test, `Doubtful` covers the first. The second is what `ReuseSound` asks of
  stage 2, but the property only looks at the newest result of each package hash, and `chooseEntry` is
  stricter.
- `gap.seed`, the part of a gap that leaves out all entries of the seed. It cannot be taken out alone at this
  commit: see finding 3.

## Findings at `ba502b3`

These are violations of the properties by the code as it is, and not by a `Break`. Each one was replayed
against the code with a test of `internal/cache` that fails. The checks `finding-1` to `finding-4` expect the
violation, so that the command says when one is gone, and `finding-N/fixed` shows that the model holds with
the `Fix` switch, which says what could be changed.

### 1. A doubt that is settled within its package hash is dropped for all versions of the test

`hiddenDoubts` (`doubt.go`) drops a doubt that any entry with the same package hash settles. But whether a
doubt is settled depends on the version of the test (`Entry.unsettled`): a result for another version of the
test does not settle it for this one. So an older Survived with another package hash is reused, in stage 1
(`Current`) and in stage 2 (`Candidates`), although the doubt speaks against it. If the result that settles
the doubt has a third package hash, the same Survived is, correctly, not reused.

Counterexample (`rewritten.cfg`, 10 steps): a run saves Survived for hash a. The test is rewritten (hash b). A
run saves Survived with the test Unchecked for b, and another one Killed for b. The package goes back to a: the
next run reuses the first Survived in stage 1.

`Fix = {"KeepSettledDoubts"}`: `hiddenDoubts` returns the doubts whether they are settled or not, and leaves
that question to `Doubtful` and `unseenDoubts`, which ask it for a version of the test.

### 2. A run does not take over a doubt that it saw in stage 1 if the stage 2 lookup gives up

`Current` marks the segments with the package hash of the run as seen. If the entry there is a doubt, the run
goes on to stage 2. If that lookup gives up because a segment stays in use by another program
(`SegmentStore.load` returns `complete = false`), `loadStage2` returns nothing, so the run does not hear
about the doubt (`openDoubts`) and does not check a pass again. `unseenDoubts` then skips the segment because
it is seen, and `Save` writes a Survived with nothing Unchecked over the doubt.

Counterexample (`gives-up.cfg`, 7 steps): a run saves Survived with the test Unchecked for hash a. The next run
with hash a looks it up in stage 1, cannot use it, gets nothing in stage 2, evaluates the mutant, sees the
test pass, and saves Survived.

`Fix = {"ForgetSeen"}`: a lookup that gives up forgets what the run has seen, so that `Save` reads all
segments, as it does after a run that looked nothing up.

### 3. A gap that drops the seed keeps entries that a newer entry of the seed speaks against

When the limits of stage 2 skip a segment of the store's own directory, `loadStage2` leaves out all entries of
the seed (`gap.seed`), because a doubt in the skipped segment could speak against them. But an entry of the
store's own directory that is newer than the gap stays, also if an entry of the seed is newer still and speaks
against it: a doubt, or a Killed against a Survived. The run reuses the entry. For a doubt, `Save` takes it
over afterwards (`unseenDoubts`), so the store is right again, but the report of that run is not.

Counterexample (`gap-seed.cfg`, 9 steps): two runs save Killed for hash a. The seed gets a newer Survived for
hash b. A run with hash b reads one segment of hash a in stage 2, skips the other, drops the seed, and reuses
the Killed.

`Fix = {"GapSeedTime"}`: a gap that drops the seed reaches up to the newest segment of the seed, so that
nothing older than what was dropped is left.

The check `finding-3` has the fix of finding 4 on, so that this is the only way in which `gap-seed.cfg` can
fail, and `finding-3/fixed` has both fixes.

### 4. An entry of the seed that is held back is not seen when it says the opposite

An entry of the seed is not used while the newest entry with its package hash in the store's own directory is
a doubt (`heldBack`, which `mergeEntries` applies to the segments of one package hash). The reason is that the
run of the seed did not know about the doubt, so its Survived says nothing about it. But `heldBack` hides a
Killed of the seed too, and it goes on hiding the entry after a result with another package hash has settled
the doubt. A stage 2 lookup (`Candidates`) then does not return the entry of the seed. So `chooseEntry` cannot
see that it is newer than a result with another package hash and says the opposite, and reuses that result
where it would otherwise evaluate the mutant.

Counterexample (`seed.cfg`, 9 steps): a run saves Survived with the test Unchecked for hash a, and another one
Killed for hash b, which settles the doubt. A run with hash a cannot use the doubt in stage 1. The seed gets a
newer Survived for hash a. In stage 2, the run does not get it, and reuses the Killed.

The code does the same the other way round: with a doubt for hash b and a later Survived for hash a in the
store's own directory, a newer Killed for hash b in the seed is not returned to a run with a third package
hash, which reuses the Survived. Without the doubt, the lookup returns both results, and `chooseEntry`
evaluates the mutant because they disagree.

`Fix = {"DropHeldBack"}`: `mergeEntries` does not hold entries of the seed back. The doubt is not lost by
that: it is still one of the entries (`hiddenDoubts`), an entry of the seed does not supersede it
(`CandidateEntry.supersedes`), and so `Doubtful` rejects a Survived of the seed that it speaks against. The
check `break/SeedRule` shows that the model fails without that rule. Another way would be to go on keeping the
entries of the seed from being reused, but to return them for the comparison in `chooseEntry`. The model only
says that the properties hold with the first one.

## What is not covered

- One package, one mutant, one test, one `ScopeHash`. Entries with several tests, of which some are Unchecked
  and some not, are not in the model, nor is `carriedOver` choosing among tests.
- When an entry is still valid for the run (`chooseEntry` with `cache.Plan`: the hashes of the tests, the
  timeout, `WithinLimit` for a Timeout at the hit limit, `noInfection`) is one number, the version of the test.
  `TestWithinLimit`, `TestChooseEntry` and `TestVerifyReuse` cover the rules themselves.
- A listing of the directory is one moment. A listing that shows a file twice or not at all while other
  processes create and delete files is not in the model.
- A run looks a package up once in each stage, and saves once. The earlier lookup of a run that selects mutants
  by the tests that changed (`selection`, `--include-test-changes`), and a run that saves several updates of a
  package (with what `compact` does about `seen`), are not in the model.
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
- `heldBack` works on the segments of one package hash (`mergeEntries`). So a doubt in the store's own
  directory does not hold back a newer entry of the seed with another package hash. `Doubtful` still rejects a
  Survived there. A Killed is used, which is what `CandidateEntry.supersedes` says about the seed. What
  `heldBack` does hide is finding 4.
- After results are removed (a cutFile), a Survived of the seed that a doubt in the store's own directory spoke
  against is used again, if the doubt was removed. This is what the comment of `Clean` says.

## Keeping the model true

The model is worth something only while it describes the code. `go run ./tools/modelcheck` says which of the
files in `covers` (`checks.json`) differ from the `sync` commit. `.agents/skills/verify-cache-soundness/SKILL.md`
says what to do then, and how to tell a bug in the code from an error in the model.
