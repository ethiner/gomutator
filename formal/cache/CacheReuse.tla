----------------------------- MODULE CacheReuse -----------------------------
(***************************************************************************)
(* How gomutator reuses the previous results of one mutant from a cache    *)
(* directory that several processes share (internal/cache.SegmentStore,    *)
(* and chooseEntry and openDoubts in internal/runner).                     *)
(*                                                                         *)
(* README.md says which commit this describes, which function each         *)
(* definition stands for, and what is left out.  The words are those of    *)
(* the code: a segment is one file of the store, a doubt is a Survived     *)
(* whose test is Unchecked, the seed is a second directory that is only    *)
(* read, a gap is what a lookup leaves out because of its limits, and a    *)
(* cut is the time up to which results were removed.                       *)
(*                                                                         *)
(* There is one package, one mutant, and one test that covers it.  The     *)
(* status of an entry is                                                   *)
(*     "S"  Survived, with nothing Unchecked                               *)
(*     "U"  Survived, with the test Unchecked: a doubt                     *)
(*     "K"  Killed by the test, which was run alone                        *)
(*     "T"  Timeout, which says nothing about what the test does           *)
(*                                                                         *)
(* The properties are written in ghost state, which the code does not      *)
(* have: ideal (every entry that was ever saved, with what its run could   *)
(* know), forgot (the entries that a cut removed), and for each run the    *)
(* entry that it reused and the entries that were there when it looked.    *)
(* They do not read the segments, so nothing that goes wrong on the way    *)
(* from a Save to a lookup can make them hold.                             *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    FPs,            \* package hashes: the states of the package that runs are made in
    Rewritten,      \* the package hashes in which the test has another version (Entry.TestHashes)
    Runs,           \* the runs, which are natural numbers: a run is also its writer
    Modes,          \* the kinds of run that can happen, a subset of {"normal", "late", "nocache", "other"}
    Outcomes,       \* what an evaluation can find, a subset of {"K", "T", "U", "Sq", "Sp"}
    MaxActive,      \* how many runs can be going on at the same time
    InOrder,        \* TRUE: the runs start in the order of their numbers
    MaxOther,       \* stage 2 reads this many segments of other package hashes (maxWhole, maxPart)
    MaxStage1,      \* stage 1 reads this many segments of other package hashes (maxSegmentBytes)
    CompactAt,      \* compactThreshold
    MaxCompactions, \* how often segments are combined
    MaxCuts,        \* how often results are removed
    SeedWriter,     \* the writer of the segments in the seed, a natural number that is not in Runs
    SeedStatuses,   \* the statuses that the seed can get entries with
    MaxSeedSaves,   \* how many segments the seed gets
    StoppedClock,   \* TRUE: the clock stands still.  FALSE: every Save reads a later time
    LoadMayFail,    \* TRUE: the stage 2 lookup can give up (SegmentStore.load returns complete = false)
    Break,          \* the guards of the code that are taken out, to see the properties fail (README.md)
    Fix             \* the changes to the code that are tried out (README.md); there are none now

VARIABLES
    files,      \* the segments in both directories
    cut,        \* the time of the highest cutFile in the store's own directory, or 0
    now,        \* the clock
    run,        \* [Runs -> what the run knows]
    comp,       \* the process that combines segments
    budget,     \* how much of MaxCompactions, MaxCuts and MaxSeedSaves is used, and the next new writer
    ideal,      \* ghost: all entries that were ever saved
    forgot      \* ghost: the ids of the entries that a cut removed

vars == <<files, cut, now, run, comp, budget, ideal, forgot>>

\* The version of the test in each state of the package.
TestVer == [p \in FPs |-> IF p \in Rewritten THEN 2 ELSE 1]

Max(S) == CHOOSE x \in S : \A y \in S : y <= x
Larger(a, b) == IF a >= b THEN a ELSE b

-----------------------------------------------------------------------------
(* Entries.  A stored entry is [st, at, wr] (storedEntry).  A candidate    *)
(* entry also says where it comes from: [st, at, wr, seed, fp, repl, setl] *)
(* (CandidateEntry; repl is Replaced, and setl says that the doubt is in   *)
(* Settled and not in Unchecked, for the version of the test in fp).       *)

\* CandidateEntry.Compare
Newer(a, b) ==
    \/ a.at > b.at
    \/ a.at = b.at /\ a.wr > b.wr
    \/ a.at = b.at /\ a.wr = b.wr /\ ~a.seed /\ b.seed

SamePlace(a, b) == a.at = b.at /\ a.wr = b.wr /\ a.seed = b.seed

Newest(S) == CHOOSE x \in S : \A y \in S : ~Newer(y, x)

\* loadedSegment.entry, after segment.drop(c)
Lift(f, part, c) ==
    { [st |-> e.st, at |-> e.at, wr |-> e.wr, seed |-> f.dir = "seed", fp |-> f.fp, repl |-> FALSE,
        setl |-> FALSE] :
        e \in {x \in part : x.at > c} }

EntriesIn(segs, c) == UNION { Lift(f, f.ents, c) : f \in segs }

\* history
History(segs, c) == UNION { Lift(f, f.ents \cup f.notes, c) : f \in segs }

\* Only with Break: the entries of the seed are not returned if the newest entry that is not from it is Unchecked.
HeldBack(segs, c) ==
    LET own == {e \in EntriesIn(segs, c) : ~e.seed}
    IN  "HeldBack" \in Break /\ own # {} /\ Newest(own).st = "U"

\* mergeEntries, as a set with one entry or none
Merge(segs, c) ==
    LET all    == EntriesIn(segs, c)
        usable == IF HeldBack(segs, c) THEN {e \in all : ~e.seed} ELSE all
    IN  IF usable = {} THEN {} ELSE {Newest(usable)}

\* CandidateEntry.supersedes
Supersedes(e, d) == Newer(e, d) /\ (d.seed \/ ~e.seed \/ "SeedRule" \in Break)

\* Entry.verified, CandidateEntry.Settles
Verified(e) == e.st \in {"S", "K"}
Settles(e, d) == Supersedes(e, d) /\ Verified(e)

\* condense: besides newest, the newest doubt and the newest entry that can settle one, of the store's
\* own directory, and those of the seed that are newer still.  The code also keeps which version of the test
\* (Entry.TestHashes) the latter had.  Here, that is TestVer of the package hash.  Only an entry of the store's
\* own directory replaces another one there.
Kind(e) == IF e.st = "U" THEN "doubt" ELSE IF Verified(e) THEN "settled" ELSE "none"

Condense(all, newest) ==
    LET added(e) == /\ Kind(e) # "none"
                    /\ ~(Kind(e) = "doubt" /\ "CondenseDoubts" \in Break)
                    /\ ~\E x \in all : Kind(x) = Kind(e) /\ Newer(x, e) /\ (e.seed \/ ~x.seed)
    IN  { [st |-> IF Kind(e) = "doubt" THEN "U" ELSE "S", at |-> e.at, wr |-> e.wr, seed |-> e.seed,
           fp |-> e.fp, repl |-> e.seed \/ \E x \in all : ~x.seed /\ Newer(x, e), setl |-> FALSE] :
            e \in {x \in all : ~SamePlace(x, newest) /\ added(x)} }

\* hiddenDoubts: a doubt that an entry with the package hash settles is still there for results with another
\* version of the test
HiddenDoubts(all, newest) ==
    IF "HiddenDoubts" \in Break THEN {}
    ELSE LET doubts == { [d EXCEPT !.setl = \E n \in all : Settles(n, d)] : d \in {x \in Condense(all, newest) : x.st = "U"} }
         IN  {d \in doubts : ~d.setl \/ "SettledForAll" \notin Break}

\* The zero value of a CandidateEntry, for a package hash without an entry of the mutant.
NoEntry(p) == [st |-> "none", at |-> 0, wr |-> 0, seed |-> FALSE, fp |-> p, repl |-> FALSE, setl |-> FALSE]

\* candidates and EntriesOf: for each package hash, the merged entry and the doubts besides it
EntriesOf(segs, c) ==
    UNION { LET of == {f \in segs : f.fp = p}
                m  == Merge(of, c)
            IN  m \cup HiddenDoubts(History(of, c), IF m = {} THEN NoEntry(p) ELSE CHOOSE e \in m : TRUE) :
            p \in {f.fp : f \in segs} }

\* Entry.unsettled for a result with the version v of the test, and CandidateEntry.Doubtful
Unsettled(d, v, entries) ==
    /\ ~(d.setl /\ TestVer[d.fp] = v)
    /\ ~\E n \in entries : TestVer[n.fp] = v /\ Settles(n, d)
Doubtful(e, entries) ==
    \E d \in entries : d.st = "U" /\ ~Supersedes(e, d) /\ Unsettled(d, TestVer[e.fp], entries)

\* openDoubts (internal/runner)
OpenDoubts(entries) == \E d \in entries : d.st = "U" /\ ~d.setl /\ ~\E e \in entries : Settles(e, d)

\* chooseEntry (internal/runner) for a run with the version v of the test, as a set with one entry or none
ChooseEntry(entries, v) ==
    LET valid    == {e \in entries : e.st \in {"S", "K", "T"} /\ TestVer[e.fp] = v}
        current  == {e \in entries : ~e.repl}
        own      == {e \in current : ~e.seed}
        newestIsDoubt(S) == S # {} /\ Newest(S).st = "U"
        disagree == (\E e \in valid : e.st = "K") /\ (\E e \in valid : e.st = "S")
    IN  IF \/ valid = {}
           \/ newestIsDoubt(current)
           \/ newestIsDoubt(own)
           \/ disagree
        THEN {}
        ELSE LET e == Newest(valid)
             IN  IF Doubtful(e, entries) /\ "Doubtful" \notin Break THEN {} ELSE {e}

-----------------------------------------------------------------------------
(* Files.  A segment is [dir, fp, at, wr, ents, notes]: ents holds the     *)
(* entry of the mutant or nothing (segment.Mutants), and notes what is     *)
(* left of the entries that were replaced (segment.Doubts).                *)

Name(f) == <<f.dir, f.fp, f.at, f.wr>>
Own == {f \in files : f.dir = "own"}
Seed == {f \in files : f.dir = "seed"}

\* SegmentStore.list: what a run finds, without the segments that are cut off
Listed == {f \in files : f.at > cut}

\* newestFirst
Before(g, f) ==
    \/ g.at > f.at
    \/ g.at = f.at /\ g.wr > f.wr
    \/ g.at = f.at /\ g.wr = f.wr /\ g.dir = "own" /\ f.dir = "seed"

NoGap == [at |-> 0, seed |-> FALSE]

\* gapOf
GapOf(skipped) ==
    IF skipped = {} THEN NoGap
    ELSE [at |-> Max({f.at : f \in skipped}), seed |-> "GapSeed" \notin Break /\ \E f \in skipped : f.dir = "own"]

\* gap.covers
Covers(g, at, seed) == at <= g.at \/ (g.seed /\ seed)

\* chooseStage1: all segments with the package hash p, and those of the other hashes that can have a
\* doubt about a Survived in them, until there are too many
Stage1(p) ==
    LET same    == {f \in Listed : f.fp = p}
        m       == Merge(same, cut)
        clean   == m # {} /\ (CHOOSE e \in m : TRUE).st = "S"
        e       == CHOOSE x \in m : TRUE
        matter  == IF clean /\ "Stage1Others" \notin Break
                   THEN {f.fp : f \in {g \in Listed : g.fp # p /\ (g.at >= e.at \/ (e.seed /\ g.dir = "own"))}}
                   ELSE {}
        others  == {f \in Listed : f.fp \in matter}
        read    == {f \in others : Cardinality({g \in others : Before(g, f)}) < MaxStage1}
        gap     == GapOf(others \ read)
        entries == EntriesOf(same \cup read, cut)
        \* SegmentStore.Current and reuseAll (internal/runner)
        usable  == /\ m # {}
                   /\ e.st # "U"
                   /\ clean => /\ ~(Covers(gap, e.at, e.seed) /\ "Stage1Gap" \notin Break)
                               /\ ~Doubtful(e, entries)
    IN  [same |-> same, use |-> IF usable THEN m ELSE {}]

\* chooseStage2 and readStage2: the newest segments, until the next one of another package hash is one
\* too many, without what is in the gap.  If that has the entries of the seed, it reaches up to the newest of them.
Stage2(p) ==
    LET limited(f) == f.fp # p
        tooMany == {f \in Listed : limited(f) /\ Cardinality({g \in Listed : limited(g) /\ Before(g, f)}) >= MaxOther}
        read    == {f \in Listed : \A s \in tooMany : Before(f, s)}
        left    == GapOf(Listed \ read)
        gap     == IF "Stage2Gap" \in Break THEN NoGap
                   ELSE IF left.seed /\ "GapSeedTime" \notin Break
                   THEN [left EXCEPT !.at = Max({left.at} \cup {f.at : f \in Seed \cap Listed})]
                   ELSE left
        segs    == {f \in read : ~Covers(gap, f.at, f.dir = "seed")}
    IN  [gap |-> gap, entries |-> EntriesOf(segs, Larger(cut, gap.at))]

\* unseenDoubts for a run that saves a Survived with nothing Unchecked: whether there is a doubt to take over
CarryOver(r) ==
    LET g       == run[r].gap
        read    == {f \in Listed : Name(f) \notin run[r].seen \/ g # NoGap}
        seen    == {f \in read : Name(f) \in run[r].seen}
        unseen  == read \ seen
        entries == EntriesOf(seen, cut)
    IN  \/ "CarryUnseen" \notin Break /\ \E d \in History(unseen, cut) : d.st = "U"
        \/ "CarryGap" \notin Break /\
              \E d \in entries : d.st = "U" /\ Covers(g, d.at, d.seed) /\ Unsettled(d, TestVer[run[r].fp], entries)

\* SegmentStore.save: past the newest segment and what was removed
SaveTime(newest) ==
    LET clock == IF StoppedClock THEN 1 ELSE now + 1
    IN  IF "PastNewest" \in Break THEN clock ELSE Larger(clock, newest + 1)

NewestListed(L) == IF L = {} THEN cut ELSE Max({f.at : f \in L})

-----------------------------------------------------------------------------
(* Ghost: what the properties are about.  An ideal entry is                *)
(*   [id, st, at, wr, seed, fp, known, basis, src]                         *)
(* known holds the ids of the entries that were on disk when its run       *)
(* listed the directory to save it.  basis says what a Survived rests on:  *)
(* "quiet" (the test passed with nothing else running), "plain" (it        *)
(* passed, and the run had no reason to check again), or "reuse" (it is    *)
(* the entry src, which the run found still valid).                        *)

Id(e) == <<e.wr, e.at, e.seed>>
IdealIds == {x.id : x \in ideal}

\* x is newer than y: x was made knowing y, or the other way round, and only if neither is so, as two
\* runs that save at the same moment, the times and writers decide (SegmentStore.Save).
RefNewer(x, y) ==
    IF y.id \in x.known THEN TRUE
    ELSE IF x.id \in y.known THEN FALSE
    ELSE Newer(x, y)

\* The seed's run did not know about the store's own directory (SegmentStore).
RefSupersedes(e, d) == RefNewer(e, d) /\ (d.seed \/ ~e.seed)
RefSettles(n, d) == RefSupersedes(n, d) /\ n.st \in {"S", "K"}

\* The entry e was right to reuse for a run with the version v of the test, given the entries with the
\* ids in live: those that were saved and not removed when the run looked.
ReuseOK(e, live, stage, v) ==
    LET L == {x \in ideal : x.id \in live}
    IN  /\ e \in L                                          \* what was removed stays removed
        /\ ~\E y \in L : y.fp = e.fp /\ RefNewer(y, e)      \* no newer result with its package hash
        /\ e.st = "S" =>                                    \* no doubt about it that nothing settles
              ~\E d \in L : /\ d.st = "U"
                            /\ ~RefSupersedes(e, d)
                            /\ ~\E n \in L : TestVer[n.fp] = v /\ RefSettles(n, d)
        /\ (stage = 2 /\ e.st \in {"S", "K"}) =>            \* no newer result that says the opposite
              ~\E o \in L : /\ o.fp # e.fp
                            /\ TestVer[o.fp] = v
                            /\ {o.st, e.st} = {"S", "K"}
                            /\ RefNewer(o, e)
                            /\ ~\E y \in L : y.fp = o.fp /\ RefNewer(y, o)

\* INVARIANT.  No run reuses a result that a result it could have found speaks against.
ReuseSound ==
    \A r \in Runs : \A u \in run[r].used :
        \E e \in ideal : e.id = Id(u) /\ ReuseOK(e, run[r].live, run[r].stage, TestVer[run[r].fp])

\* INVARIANT.  No run saves a Survived with nothing Unchecked over a doubt that was on disk when it listed
\* the directory to save, that nothing settles, and that it did not check itself.
SaveSound ==
    \A x \in ideal :
        (~x.seed /\ x.st = "S" /\ x.basis # "quiet") =>
            \A d \in ideal :
                (d.id \in x.known /\ d.id \notin forgot /\ d.st = "U") =>
                    \/ \E n \in ideal : /\ n.id \in x.known
                                        /\ RefSettles(n, d)
                                        /\ x.basis = "reuse" => TestVer[n.fp] = TestVer[x.fp]
                    \/ x.basis = "reuse" /\ \E s \in ideal : s.id = x.src /\ RefSupersedes(s, d)

-----------------------------------------------------------------------------
(* Runs.                                                                   *)

Idle == [pc |-> "idle", fp |-> CHOOSE p \in FPs : TRUE, seen |-> {}, gap |-> NoGap,
         res |-> [st |-> "none", basis |-> "none", src |-> <<>>], at |-> 0, carry |-> FALSE,
         known |-> {}, used |-> {}, live |-> {}, stage |-> 0]

Active == {r \in Runs : run[r].pc \notin {"idle", "done"}}

Live == IdealIds \ forgot

\* The run r can start now, on the package in the state p, as a run of the kind m:
\*   "normal"   Run looks the package up for stage 1, and for stage 2 if that is not enough
\*   "late"     the mutants are selected by their covering tests, so there is no stage 1 (selection.late)
\*   "nocache"  nothing is looked up (Config.NoReuse)
\*   "other"    the mutant is not one of those that the run evaluates: it saves results of others only
Starts(r, m) ==
    /\ run[r].pc = "idle"
    /\ m \in Modes
    /\ Cardinality(Active) < MaxActive
    /\ InOrder => \A q \in Runs : q < r => run[q].pc # "idle"

\* What the evaluation o leaves to save.  "Sq" is a Survived for which the test passed with nothing else
\* running, and "Sp" one for which it just passed.  A run that knows about an open doubt (openDoubts,
\* markUnchecked) checks a pass again with nothing else running, or leaves it Unchecked
\* (evaluator.recheck), so it has no "Sp".
Evaluated(o) ==
    [st |-> IF o \in {"Sq", "Sp"} THEN "S" ELSE o,
     basis |-> CASE o = "Sq" -> "quiet" [] o = "Sp" -> "plain" [] OTHER -> "none",
     src |-> <<>>]

\* Stage 1: SegmentStore.Current and reuseAll.  If the entry with the package hash of the run can be
\* used, the run is over for this package and has nothing to save.
LookUpStage1(r, p) ==
    /\ Starts(r, "normal")
    /\ LET s == Stage1(p)
           seen == {Name(f) : f \in s.same}
       IN  run' = [run EXCEPT ![r] =
                      IF s.use # {}
                      THEN [Idle EXCEPT !.pc = "done", !.fp = p, !.used = s.use, !.live = Live, !.stage = 1]
                      ELSE [Idle EXCEPT !.pc = "stage2", !.fp = p, !.seen = seen]]
    /\ UNCHANGED <<files, cut, now, comp, budget, ideal, forgot>>

\* Stage 2: SegmentStore.Candidates, then chooseEntry.  The run either finds an entry that is still valid,
\* which it saves again with its own package hash, or evaluates the mutant and finds o.
LookUpStage2(r, p, o) ==
    /\ \/ Starts(r, "late")
       \/ run[r].pc = "stage2" /\ run[r].fp = p
    /\ o \in Outcomes
    /\ LET s == Stage2(p)
           e == ChooseEntry(s.entries, TestVer[p])
           seen == run[r].seen \cup {Name(f) : f \in Listed}
       IN  IF e # {}
           THEN run' = [run EXCEPT ![r] =
                           [Idle EXCEPT !.pc = "list", !.fp = p, !.seen = seen, !.gap = s.gap, !.used = e,
                                        !.live = Live, !.stage = 2,
                                        !.res = [st |-> (CHOOSE x \in e : TRUE).st, basis |-> "reuse",
                                                 src |-> Id(CHOOSE x \in e : TRUE)]]]
           ELSE /\ (OpenDoubts(s.entries) /\ "Hint" \notin Break) => o # "Sp"
                /\ run' = [run EXCEPT ![r] =
                               [Idle EXCEPT !.pc = "list", !.fp = p, !.seen = seen, !.gap = s.gap,
                                            !.res = Evaluated(o)]]
    /\ UNCHANGED <<files, cut, now, comp, budget, ideal, forgot>>

\* The stage 2 lookup gives up because a segment stays in use by another program (SegmentStore.load returns
\* complete = false): there are no previous results, and the store forgets which segments the run has seen (forget).
LookUpStage2Fails(r, o) ==
    /\ LoadMayFail
    /\ run[r].pc = "stage2"
    /\ o \in Outcomes
    /\ run' = [run EXCEPT ![r].pc = "list", ![r].res = Evaluated(o),
                          ![r].seen = IF "KeepSeen" \in Break THEN @ ELSE {}]
    /\ UNCHANGED <<files, cut, now, comp, budget, ideal, forgot>>

\* A run that looks nothing up evaluates the mutant and finds o.
EvaluateWithoutCache(r, p, o) ==
    /\ Starts(r, "nocache")
    /\ o \in Outcomes
    /\ run' = [run EXCEPT ![r] = [Idle EXCEPT !.pc = "list", !.fp = p, !.res = Evaluated(o)]]
    /\ UNCHANGED <<files, cut, now, comp, budget, ideal, forgot>>

\* A run that evaluates other mutants of the package only (--only, --since, a time budget).
EvaluateOthers(r, p) ==
    /\ Starts(r, "other")
    /\ run' = [run EXCEPT ![r] = [Idle EXCEPT !.pc = "list", !.fp = p,
                                                !.res = [st |-> "other", basis |-> "none", src |-> <<>>]]]
    /\ UNCHANGED <<files, cut, now, comp, budget, ideal, forgot>>

\* SegmentStore.save, first half: unseenDoubts lists the directory and reads what the run has not seen,
\* and the time of the new segment is decided.
ListToSave(r) ==
    /\ run[r].pc = "list"
    /\ LET at == SaveTime(NewestListed(Listed))
       IN  /\ run' = [run EXCEPT ![r].pc = "write", ![r].at = at, ![r].known = IdealIds,
                                 ![r].carry = run[r].res.st = "S" /\ run[r].res.basis # "quiet" /\ CarryOver(r)]
           /\ now' = IF StoppedClock THEN now ELSE at
    /\ UNCHANGED <<files, cut, comp, budget, ideal, forgot>>

\* SegmentStore.save, second half: the segment appears under its name (createFile).
WriteSegment(r) ==
    /\ run[r].pc = "write"
    /\ LET st   == IF run[r].carry THEN "U" ELSE run[r].res.st
           ents == IF st = "other" THEN {} ELSE {[st |-> st, at |-> run[r].at, wr |-> r]}
       IN  /\ files' = files \cup {[dir |-> "own", fp |-> run[r].fp, at |-> run[r].at, wr |-> r,
                                    ents |-> ents, notes |-> {}]}
           /\ ideal' = ideal \cup
                 { [id |-> <<e.wr, e.at, FALSE>>, st |-> e.st, at |-> e.at, wr |-> e.wr, seed |-> FALSE,
                    fp |-> run[r].fp, known |-> run[r].known, basis |-> run[r].res.basis,
                    src |-> run[r].res.src] : e \in ents }
    \* A segment that gets a time up to which results were removed in the meantime never counts.
    /\ forgot' = IF run[r].res.st # "other" /\ run[r].at <= cut THEN forgot \cup {<<r, run[r].at, FALSE>>} ELSE forgot
    /\ run' = [run EXCEPT ![r] = [Idle EXCEPT !.pc = "done"]]
    /\ UNCHANGED <<cut, now, comp, budget>>

-----------------------------------------------------------------------------
(* Combining segments (compact, called by tidy after a Save and by Prune). *)

\* readPackage and the reads of compact: the segments with one package hash, if there are enough.
CompactRead(p) ==
    /\ comp.pc = "idle"
    /\ budget.compactions < MaxCompactions
    /\ LET in == {f \in Own : f.fp = p /\ f.at > cut}
       IN  /\ Cardinality(in) >= CompactAt
           /\ comp' = [pc |-> IF "CompactOrder" \in Break THEN "delete" ELSE "write", in |-> in, left |-> in,
                       cut |-> cut]
    /\ budget' = [budget EXCEPT !.compactions = @ + 1]
    /\ UNCHANGED <<files, cut, now, run, ideal, forgot>>

\* combine and createFile: the new segment, with the time of the newest one and a new writer.
CompactWrite ==
    /\ comp.pc = "write"
    /\ LET m     == Merge(comp.in, comp.cut)
           notes == Condense(History(comp.in, comp.cut),
                             IF m = {} THEN NoEntry(CHOOSE p \in FPs : TRUE) ELSE CHOOSE e \in m : TRUE)
           plain(S) == {[st |-> e.st, at |-> e.at, wr |-> e.wr] : e \in S}
           f     == CHOOSE x \in comp.in : TRUE
       IN  files' = files \cup {[dir |-> "own", fp |-> f.fp, at |-> Max({x.at : x \in comp.in}),
                                 wr |-> budget.writer, ents |-> plain(m), notes |-> plain(notes)]}
    /\ budget' = [budget EXCEPT !.writer = @ + 1]
    /\ comp' = IF "CompactOrder" \in Break \/ comp.left = {}
               THEN [pc |-> "idle", in |-> {}, left |-> {}, cut |-> 0]
               ELSE [comp EXCEPT !.pc = "delete"]
    /\ UNCHANGED <<cut, now, run, ideal, forgot>>

\* The old segments are deleted one by one.
CompactDelete(f) ==
    /\ comp.pc = "delete"
    /\ f \in comp.left
    /\ files' = files \ {f}
    /\ comp' = IF comp.left = {f}
               THEN IF "CompactOrder" \in Break THEN [comp EXCEPT !.pc = "write", !.left = {}]
                    ELSE [pc |-> "idle", in |-> {}, left |-> {}, cut |-> 0]
               ELSE [comp EXCEPT !.left = @ \ {f}]
    /\ UNCHANGED <<cut, now, run, budget, ideal, forgot>>

-----------------------------------------------------------------------------
(* Removing results (packageFiles.cut, called by tidy, Prune and Clean).   *)

\* The cutFile: all entries up to the time of the segment f do not count any more.  The callers choose f
\* by the limits (maxHashes, Limits); here it is any segment.
Cut(f) ==
    /\ "CutByHash" \notin Break
    /\ budget.cuts < MaxCuts
    /\ f \in Own
    /\ f.at > cut
    /\ cut' = f.at
    /\ forgot' = forgot \cup {x.id : x \in {y \in ideal : y.at <= f.at}}
    /\ budget' = [budget EXCEPT !.cuts = @ + 1]
    /\ UNCHANGED <<files, now, run, comp, ideal>>

\* The segments that are cut off are deleted one by one.
DeleteCutOff(f) ==
    /\ f \in Own
    /\ f.at <= cut
    /\ files' = files \ {f}
    /\ UNCHANGED <<cut, now, run, comp, budget, ideal, forgot>>

\* cutIsDone: the cutFile is deleted once it is of no use.  That a process which read the segments before
\* is not still combining them is what the code waits an hour for (tmpLimit).
CutIsDone ==
    /\ cut > 0
    /\ Own = {}
    /\ Seed = {} \/ "CutDoneSeed" \in Break
    /\ comp.pc = "idle"
    /\ cut' = 0
    /\ UNCHANGED <<files, now, run, comp, budget, ideal, forgot>>

\* Only with Break: results are removed one package hash at a time, whatever their age.
RemoveHash(p) ==
    /\ "CutByHash" \in Break
    /\ budget.cuts < MaxCuts
    /\ \E f \in Own : f.fp = p
    /\ files' = {f \in files : ~(f.dir = "own" /\ f.fp = p)}
    /\ forgot' = forgot \cup {x.id : x \in {y \in ideal : ~y.seed /\ y.fp = p}}
    /\ budget' = [budget EXCEPT !.cuts = @ + 1]
    /\ UNCHANGED <<cut, now, run, comp, ideal>>

-----------------------------------------------------------------------------
(* The seed: the directory of another store, whose runs know nothing about *)
(* this one.                                                               *)

SaveToSeed(p, st) ==
    /\ budget.seeds < MaxSeedSaves
    /\ st \in SeedStatuses
    /\ LET at == Larger(IF StoppedClock THEN 1 ELSE now + 1, NewestListed(Seed) + 1)
           e  == [st |-> st, at |-> at, wr |-> SeedWriter]
       IN  /\ files' = files \cup {[dir |-> "seed", fp |-> p, at |-> at, wr |-> SeedWriter, ents |-> {e}, notes |-> {}]}
           /\ ideal' = ideal \cup {[id |-> <<SeedWriter, at, TRUE>>, st |-> st, at |-> at, wr |-> SeedWriter,
                                    seed |-> TRUE, fp |-> p, known |-> {x.id : x \in {y \in ideal : y.seed}},
                                    basis |-> "none", src |-> <<>>]}
           /\ now' = IF StoppedClock THEN now ELSE at
           /\ forgot' = IF at <= cut THEN forgot \cup {<<SeedWriter, at, TRUE>>} ELSE forgot
    /\ budget' = [budget EXCEPT !.seeds = @ + 1]
    /\ UNCHANGED <<cut, run, comp>>

-----------------------------------------------------------------------------

Init ==
    /\ files = {}
    /\ cut = 0
    /\ now = 0
    /\ run = [r \in Runs |-> Idle]
    /\ comp = [pc |-> "idle", in |-> {}, left |-> {}, cut |-> 0]
    /\ budget = [compactions |-> 0, cuts |-> 0, seeds |-> 0, writer |-> Max(Runs \cup {SeedWriter}) + 1]
    /\ ideal = {}
    /\ forgot = {}

\* All runs are over.  Without this step, the end would count as a deadlock.
AllDone ==
    /\ \A r \in Runs : run[r].pc = "done"
    /\ UNCHANGED vars

Next ==
    \/ \E r \in Runs, p \in FPs : LookUpStage1(r, p)
    \/ \E r \in Runs, p \in FPs, o \in Outcomes : LookUpStage2(r, p, o)
    \/ \E r \in Runs, o \in Outcomes : LookUpStage2Fails(r, o)
    \/ \E r \in Runs, p \in FPs, o \in Outcomes : EvaluateWithoutCache(r, p, o)
    \/ \E r \in Runs, p \in FPs : EvaluateOthers(r, p)
    \/ \E r \in Runs : ListToSave(r)
    \/ \E r \in Runs : WriteSegment(r)
    \/ \E p \in FPs : CompactRead(p)
    \/ CompactWrite
    \/ \E f \in files : CompactDelete(f)
    \/ \E f \in files : Cut(f)
    \/ \E f \in files : DeleteCutOff(f)
    \/ CutIsDone
    \/ \E p \in FPs : RemoveHash(p)
    \/ \E p \in FPs, st \in SeedStatuses : SaveToSeed(p, st)
    \/ AllDone

Spec == Init /\ [][Next]_vars

=============================================================================
