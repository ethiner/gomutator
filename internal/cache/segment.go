package cache

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ethiner/gomutator/internal/identity"
)

// SegmentStore is a Store that any number of processes can use at the same time, for example one in
// each worktree of a repository. There are no locks: every update becomes a file of its own, a segment,
// which is never changed afterwards, and reading merges the segments. To keep their number small, several
// of them are replaced by one with the same entries from time to time (compact), and results that were not
// used for a long time are removed (Limits). The files are
//
//	<root>/.gitignore
//	<root>/v<FormatVersion>/<env>/<hash of the package path>/
//		<package hash>.<time>.<writer>.full.seg  // an update of the whole package (Update.Whole)
//		<package hash>.<time>.<writer>.part.seg  // any other update
//		<package hash>.<day>.use                 // empty: the results were used on that day (Reused)
//		<time>.<seconds>.cut                     // empty: older entries were removed at that time (cutFile)
//		<seconds>.<random number>.tmp            // being written since that time; never read
//	<root>/v<FormatVersion>/gc.<day>             // empty: there was a daily Prune on that day (Save)
//	<root>/v<FormatVersion>/run.<host>.<PID>.<seconds>.<writer>.active // empty: a run is using it (activeFile)
//
// where time is in nanoseconds since 1970 with 16 hexadecimal digits, and writer is a random number that
// tells the stores apart. The names say all that is needed to decide which segments to read, and nothing
// depends on the modification times of the files.
//
// If several segments have an entry of a mutant, the newest entry wins: the one with the highest time,
// and among those with the same time, the one with the highest writer. The result does not depend on the
// order in which segments are written or read. Entries with different package hashes do not replace each
// other, so going back to an earlier state of the code finds its results again.
//
// A store can also read a second directory, the seed, to which it never writes. Its segments count
// like the others with one exception: an entry of the seed does not settle a doubt (Entry.Unchecked) in the
// store's own directory, however new it is. The seed's run did not know about the doubt, so only a newer entry
// in the store's own directory can settle it. Until then, no Survived of the seed is used that the doubt is
// about (CandidateEntry.Doubtful). It is still returned, as is Killed, because it can speak against others.
//
// The seed is not tidied up either: its files are neither counted nor deleted.
//
// A segment that cannot be read counts as missing, and is not an error. If one is in use by another program for
// a long time, there are no results of the package at all (load).
type SegmentStore struct {
	dir, seedDir, env string
	now               func() time.Time
	writer            string // 8 hexadecimal digits
	last              int64  // time of the last segment written
	maxBytes          int64  // see chooseStage1 and chooseStage2
	maxFileBytes      int64  // see decode
	limits            Limits
	compactAt         int           // see compactThreshold
	dailyLimit        time.Duration // see dailyLimit
	loadLimit         time.Duration // see loadLimit
	// seen holds the paths of the segments that the caller knows about: what the lookups returned takes
	// them into account, or this store wrote them. Save looks for Unchecked entries in all others.
	// If a stage 2 lookup gives up, it knows about none of the package any more (forget).
	seen map[string]bool
	// gaps holds, by package path, what the last stage 2 lookup left out of the segments in seen.
	gaps map[string]gap
}

var _ Store = (*SegmentStore)(nil)

const (
	// maxWhole and maxPart limit the segments of other package hashes that a stage 2 lookup reads. There
	// can be more of those with only a few mutants each (--only), because they are small.
	maxWhole = 4
	maxPart  = 12
	// maxSegmentBytes limits the uncompressed size of the segments of other package hashes that a lookup
	// reads.
	maxSegmentBytes = 32 << 20
	// maxSingleSegmentBytes limits the uncompressed size of any one segment. It is far more than a
	// package needs, and only keeps a broken file from using up the memory.
	maxSingleSegmentBytes = 256 << 20
	// useDays is for how many days a segment or a mark of Reused shows that results are in use.
	useDays = 3
	// loadLimit is for how long load goes on if it cannot open a segment. If others keep being gone by the
	// time it opens them, it goes on for up to maxLoads times as long.
	loadLimit = 2 * time.Second
	maxLoads  = 10
	// renameLimit and openLimit are how long to retry while another program, such as a virus scanner,
	// has the file open (transient). It is longer where a result would be lost.
	renameLimit = 2 * time.Second
	openLimit   = 250 * time.Millisecond

	dayFormat = "20060102"
)

// segment is the content of a segment file: JSON compressed with gzip. It repeats what the path says, so
// that a file in the wrong place is not used.
type segment struct {
	Format   int                    `json:"Format"`
	Env      string                 `json:"Env"`
	Pkg      string                 `json:"Pkg"`
	FP       string                 `json:"FP"`
	At       int64                  `json:"At"`
	Writer   string                 `json:"Writer"`
	Whole    bool                   `json:"Whole,omitempty"`
	Warnings []string               `json:"Warnings,omitempty"`
	Mutants  map[string]storedEntry `json:"Mutants,omitempty"`
	// Doubts holds, by the keys of Mutants, what is left of older entries that are not in the segment any
	// more: what they said about doubts, with their own times and writers (condense).
	Doubts map[string][]storedEntry `json:"Doubts,omitempty"`
}

// storedEntry is an entry with the time when it was written and the writer, which decide which one is
// newer. They are those of the segment, unless it was combined from others. Then they are those of the
// segment that the entry comes from. An empty Writer stands for that of the segment.
type storedEntry struct {
	Entry
	At     int64  `json:"At"`
	Writer string `json:"Writer,omitempty"`
}

// segmentFile is what the path of a segment says about it.
type segmentFile struct {
	path   string
	fp     string
	at     int64
	writer string
	whole  bool
	seed   bool // in the seed directory
}

// loadedSegment is a segment that was read. The values of file and seg agree.
type loadedSegment struct {
	file segmentFile
	seg  *segment
	size int64 // uncompressed
}

// FPCandidate holds the previous results of a package with one package hash.
type FPCandidate struct {
	FP      string
	At      int64 // time of the newest segment
	Mutants map[string]CandidateEntry
	// Doubts holds, by the keys of Mutants, the doubts of older entries than the one in Mutants
	// (hiddenDoubts). They have nothing but ScopeHash, Unchecked, and Settled, and no Status, so they cannot be
	// used as results. They only speak against other entries (EntriesOf).
	Doubts map[string][]CandidateEntry
}

// CandidateEntry is an entry and where it comes from. Compare tells which of two is newer.
type CandidateEntry struct {
	Entry
	At     int64
	Writer string
	Seed   bool // from the seed, and not from the store's own directory
	// Replaced means that a newer entry with the same package hash has replaced this one (FPCandidate.Doubts).
	// One of the seed does not replace one of the store's own directory.
	Replaced bool
	// Settled holds, only in FPCandidate.Doubts, the tests with a doubt that another entry with the same package
	// hash has settled, and which version of the test that one had (Entry.TestHashes). The doubt still speaks
	// against results for any other version. The tests are not in Unchecked.
	Settled map[string]string
}

// OpenSegments opens the store in the directory dir for the environment env (EnvKey). seedDir is the
// directory of another store to read from, or empty. No directory needs to exist, and nothing is written
// until there is something to save. The limits are those of the environment variables (LimitsFromEnv). Prune,
// Clean, and Stats are about all environments, so env can be empty for them.
func OpenSegments(dir, seedDir, env string) *SegmentStore {
	limits, _ := LimitsFromEnv() // the CLI reports invalid values
	return &SegmentStore{
		dir:          dir,
		seedDir:      seedDir,
		env:          env,
		now:          time.Now,
		writer:       newWriter(),
		maxBytes:     maxSegmentBytes,
		maxFileBytes: maxSingleSegmentBytes,
		limits:       limits,
		compactAt:    compactThreshold,
		dailyLimit:   dailyLimit,
		loadLimit:    loadLimit,
		seen:         map[string]bool{},
		gaps:         map[string]gap{},
	}
}

// newWriter returns a random writer: 8 hexadecimal digits.
func newWriter() string {
	var id [4]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

// Current implements Store. It merges all segments with the package hash fp. Then it looks for doubts about
// what survived, also in those with other hashes that can have any (chooseStage1), and adds them to Unchecked.
// The caller does not learn about anything else in the latter, so they do not count as seen.
func (s *SegmentStore) Current(pkgPath, fp string) *Package {
	var g gap
	segs, _, _, _ := s.load(pkgPath, func(files []segmentFile, read readFunc) (out []loadedSegment) {
		out, g = chooseStage1(files, fp, s.maxBytes, read)
		return out
	})
	var same []loadedSegment
	for _, l := range segs {
		if l.file.fp == fp {
			s.seen[l.file.path] = true
			same = append(same, l)
		}
	}
	if len(same) == 0 {
		return nil
	}
	p := &Package{Mutants: map[string]Entry{}, Warnings: newestOf(same).seg.Warnings}
	views := candidates(segs)
	for key, e := range mergeEntries(same) {
		if cleanSurvived(e.Entry) {
			if g.covers(e.At, e.Seed) {
				continue
			}
			e.Unchecked = e.Doubtful(EntriesOf(views, key))
		}
		p.Mutants[key] = e.Entry
	}
	return p
}

// Previous returns the same previous results as Candidates, but merged into one entry for each mutant, for
// callers that want to see what the store has. An entry with the hash fp is preferred even if there is a newer
// one. As in Current, the doubts about what survived are in Unchecked. A run does not use it, because one entry
// is not enough to decide about reuse.
func (s *SegmentStore) Previous(pkgPath, fp string) *Package {
	return mergePackage(s.loadStage2(pkgPath, fp), fp)
}

// Candidates implements Store. It reads the newest segments (chooseStage2) and leaves out all results that
// something in the others could speak against (gap). The package hash with the newest segment comes first.
// Within one hash, the entries are merged as in Current, and doubts that were replaced are added
// (FPCandidate.Doubts). What entries with different hashes say about each other, such as a doubt about a newer
// result of the seed (SegmentStore), is up to the caller.
func (s *SegmentStore) Candidates(pkgPath, fp string) []FPCandidate {
	return candidates(s.loadStage2(pkgPath, fp))
}

// Peek implements Store. It leaves seen and gaps as they are.
func (s *SegmentStore) Peek(pkgPath, fp string) []FPCandidate {
	segs, _, _, _ := s.readStage2(pkgPath, fp)
	return candidates(segs)
}

// loadStage2 does the same as readStage2 for a caller that uses the results. The caller then knows about all
// segments that exist, except for the doubts in the gap. Save looks for these (unseenDoubts), so that they are
// not lost, but not the lookup, for which the limits are meant: most runs do not get there, or have nothing to
// save that a doubt matters for.
//
// If the lookup gives up (load), the caller learns nothing, not even about the doubts in the segments that an
// earlier lookup has seen, such as Current: those are only for a run that also hears about them here. So the
// store forgets them, and Save looks for the doubts in all segments, as if nothing had been looked up.
func (s *SegmentStore) loadStage2(pkgPath, fp string) []loadedSegment {
	segs, files, g, complete := s.readStage2(pkgPath, fp)
	if !complete {
		s.forget(pkgPath)
		return nil
	}
	for _, f := range files {
		s.seen[f.path] = true
	}
	s.gaps[pkgPath] = g
	return segs
}

// readStage2 reads the segments for stage 2, without what is in the gap g. files are all that exist. If complete
// is false, the lookup gave up, and there are no segments (load).
func (s *SegmentStore) readStage2(pkgPath, fp string) (segs []loadedSegment, files []segmentFile, g gap, complete bool) {
	segs, files, _, complete = s.load(pkgPath, func(files []segmentFile, read readFunc) (out []loadedSegment) {
		out, g = chooseStage2(files, fp, s.maxBytes, read)
		return out
	})
	if !complete {
		return nil, nil, gap{}, false
	}
	if g.seed {
		// An older entry must not be left without those of the seed that are left out.
		if i := slices.IndexFunc(files, func(f segmentFile) bool { return f.seed }); i >= 0 {
			g.at = max(g.at, files[i].at)
		}
	}
	segs = slices.DeleteFunc(segs, func(l loadedSegment) bool { return g.covers(l.file.at, l.file.seed) })
	for _, l := range segs {
		l.seg.drop(g.at)
	}
	return segs, files, g, true
}

// forget makes the store treat the package pkgPath as if nothing of it had been looked up or saved. The files are
// not needed, because they may be what cannot be listed.
func (s *SegmentStore) forget(pkgPath string) {
	own, seed := s.packageDir(s.dir, pkgPath), s.packageDir(s.seedDir, pkgPath)
	maps.DeleteFunc(s.seen, func(path string, _ bool) bool {
		dir := filepath.Dir(path)
		return dir == own || dir == seed
	})
	delete(s.gaps, pkgPath)
}

// gap says which entries a lookup has to leave out because it did not read all segments, for the sake of its
// limits. It is the same as with a cutFile: if an entry is left, all newer ones have to be there too, because
// one of them could speak against it. In addition, a doubt in the store's own directory speaks against entries
// of the seed that are newer (SegmentStore), so none of the latter is left if any segment of the former is
// missing. As these can speak against others too, stage 2 then leaves out all entries up to the newest segment of
// the seed (readStage2). The zero value means that nothing was left out.
type gap struct {
	at   int64 // all entries up to this time
	seed bool  // all entries of the seed
}

// gapOf returns the gap if skipped, the newest first, are not read.
func gapOf(skipped []segmentFile) gap {
	if len(skipped) == 0 {
		return gap{}
	}
	return gap{skipped[0].at, slices.ContainsFunc(skipped, func(f segmentFile) bool { return !f.seed })}
}

// covers reports whether an entry of the time at, from the seed or not, is in the gap.
func (g gap) covers(at int64, seed bool) bool { return at <= g.at || g.seed && seed }

// Reused implements Store. It leaves a mark that the results are still in use, unless a segment or an
// earlier mark from the last few days (useDays) shows it already. The mark is only a hint, so errors are
// ignored.
func (s *SegmentStore) Reused(pkgPath, fp string) {
	if !isHex(fp) {
		return
	}
	dir := s.packageDir(s.dir, pkgPath)
	now := s.now().UTC()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if h, used, ok := lastUse(e.Name()); ok && h == fp && dayNumber(now)-dayNumber(used) < useDays {
			return
		}
	}
	if s.makeDir(dir) != nil {
		return
	}
	// The file may exist by now, which is just as good.
	if f, err := os.OpenFile(filepath.Join(dir, fp+"."+now.Format(dayFormat)+".use"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); err == nil {
		f.Close()
	}
}

// Save implements Store. Each update becomes one segment with just the entries in it.
//
// A run that finds that a mutant survives does not know that another run, which finished in the meantime,
// has doubts about some of the tests that passed (Entry.Unchecked). As the newer entry, it would hide
// them. So Save looks at the segments that the caller has not seen, and adds these tests to the
// Unchecked of the new entry, except for those in Update.QuietTests. If nothing of the package was looked
// up, as with --no-cache, those are all segments. If it cannot find out, there is a doubt about all tests, so
// that the entry is not used. Two runs that save at the very same moment can still miss each other.
//
// The same goes for doubts that a lookup did not return because of its limits (gap), unless they are settled.
//
// After each update, Save combines the segments with its package hash if there are many (compact), and removes
// the package hashes of the package that were saved the longest time ago if there are more than maxHashes.
// Without updates, which means that the run is over, the first call of the day in any process applies the
// limits to the whole directory (Prune). It is not done earlier, because it could remove results that the run
// is about to use. Save does not report errors of any of this, because the results are saved.
func (s *SegmentStore) Save(updates ...Update) error {
	if len(updates) == 0 {
		s.daily()
	}
	for _, u := range updates {
		if err := s.save(u); err != nil {
			return err
		}
	}
	return nil
}

func (s *SegmentStore) save(u Update) error {
	if !isHex(u.Fingerprint) {
		return fmt.Errorf("could not save the results of %s: invalid package hash %q", u.PkgPath, u.Fingerprint)
	}
	doubts, newest, complete := s.unseenDoubts(u)
	// Go past the newest segment and what was removed, so that this one wins and has a new name even if the
	// clock stands still or was set back, or if that of another machine is ahead.
	at := max(s.now().UnixNano(), s.last+1, newest+1)
	seg := segment{
		Format:   FormatVersion,
		Env:      s.env,
		Pkg:      u.PkgPath,
		FP:       u.Fingerprint,
		At:       at,
		Writer:   s.writer,
		Whole:    u.Whole,
		Warnings: u.Warnings,
		Mutants:  make(map[string]storedEntry, len(u.Entries)),
	}
	for key, e := range u.Entries {
		if cleanSurvived(e) {
			tests := doubts[mutantScope{key, e.ScopeHash}]
			if !complete {
				tests = e.Tests
			}
			e.Unchecked = carriedOver(e, tests, u.QuietTests[key])
		}
		seg.Mutants[key] = storedEntry{Entry: e, At: at}
	}
	data, _, err := encode(&seg)
	if err != nil {
		return err
	}
	dir := s.packageDir(s.dir, u.PkgPath)
	path := filepath.Join(dir, segmentName(u.Fingerprint, at, s.writer, u.Whole))
	err = retry(renameLimit, dirRemoved, func() error {
		if err := s.makeDir(dir); err != nil {
			return err
		}
		return createFile(path, data, s.now(), false)
	})
	if err != nil {
		return err
	}
	s.last = at
	s.seen[path] = true
	s.tidy(dir, u.PkgPath, u.Fingerprint)
	return nil
}

// mutantScope identifies a mutant with the code around it (Entry.ScopeHash).
type mutantScope struct{ key, scope string }

// unseenDoubts returns the Unchecked tests in the segments of the package of u that the caller has not
// seen, if u has entries for which they matter. newest is the time of the newest segment, or that up to which
// entries were removed if there is none. The segments stay unseen, because the caller does not learn about
// them. complete is false if some of them could not be read (load).
//
// It also returns the doubts in the gap of the last lookup, but only those that nothing in the segments of that
// time settles (Entry.unsettled). Of these doubts, the caller would not have heard without the limits either.
// If they were added, they would come back with each new package hash for as long as there are so many segments.
// For segments that the caller has not seen at all, it does not matter whether a doubt is settled, because the
// caller did not know about that result either. If there is a gap, all segments are read, without a limit. That
// is no more than after a run that looked up nothing, and there are never many (tidy).
func (s *SegmentStore) unseenDoubts(u Update) (doubts map[mutantScope][]string, newest int64, complete bool) {
	needed := false
	for _, e := range u.Entries {
		needed = needed || cleanSurvived(e)
	}
	g := s.gaps[u.PkgPath]
	segs, files, newest, complete := s.load(u.PkgPath, func(files []segmentFile, read readFunc) []loadedSegment {
		var out []loadedSegment
		for _, f := range files {
			if needed && (!s.seen[f.path] || g != gap{}) {
				if l, err := read(f, -1); err == nil {
					out = append(out, l)
				}
			}
		}
		return out
	})
	if len(files) > 0 {
		newest = files[0].at
	}
	var seen, unseen []loadedSegment
	for _, l := range segs {
		if s.seen[l.file.path] {
			seen = append(seen, l)
		} else {
			unseen = append(unseen, l)
		}
	}
	doubts = map[mutantScope][]string{}
	for key, entries := range history(unseen) {
		for _, e := range entries {
			ms := mutantScope{key, e.ScopeHash}
			doubts[ms] = append(doubts[ms], e.Unchecked...)
		}
	}
	views := candidates(seen)
	for key, e := range u.Entries {
		if entries := EntriesOf(views, key); cleanSurvived(e) {
			for _, d := range entries {
				if g.covers(d.At, d.Seed) {
					ms := mutantScope{key, e.ScopeHash}
					doubts[ms] = append(doubts[ms], e.unsettled(d, entries)...)
				}
			}
		}
	}
	return doubts, newest, complete
}

// cleanSurvived reports whether e is a Survived that can be reused as far as Unchecked is concerned.
func cleanSurvived(e Entry) bool { return e.Status == "Survived" && len(e.Unchecked) == 0 }

// carriedOver returns those of doubts that apply to e, sorted: tests that e is based on and that are not in
// quiet. It returns nil if there are none.
func carriedOver(e Entry, doubts, quiet []string) []string {
	var out []string
	for _, t := range doubts {
		if (e.AllTests || slices.Contains(e.Tests, t)) && !slices.Contains(quiet, t) {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Compare returns a positive number if e is newer than other, a negative one if it is older, and 0 if
// neither is. The one with the higher At is newer, or if they are equal, the one with the higher Writer. If
// these are equal too, one of the store's own directory counts as newer than one of the seed.
func (e CandidateEntry) Compare(other CandidateEntry) int {
	if c := cmp.Or(cmp.Compare(e.At, other.At), cmp.Compare(e.Writer, other.Writer)); c != 0 || e.Seed == other.Seed {
		return c
	}
	if e.Seed {
		return -1
	}
	return 1
}

func (l loadedSegment) entry(e storedEntry) CandidateEntry {
	return CandidateEntry{Entry: e.Entry, At: e.At, Writer: cmp.Or(e.Writer, l.file.writer), Seed: l.file.seed}
}

// mergeEntries returns the newest entry of each mutant in segs. If it is from the seed, there can be a doubt in the
// store's own directory that it does not settle (hiddenDoubts). The order of segs does not matter.
func mergeEntries(segs []loadedSegment) map[string]CandidateEntry {
	out := map[string]CandidateEntry{}
	for _, l := range segs {
		for key, stored := range l.seg.Mutants {
			e := l.entry(stored)
			if old, ok := out[key]; !ok || e.Compare(old) > 0 {
				out[key] = e
			}
		}
	}
	return out
}

// mergePackage merges segs, preferring the entries and warnings of segments with the package hash fp, and adds
// the doubts about what survived to Unchecked. It returns nil if there are no segments. The order of segs does not
// matter.
func mergePackage(segs []loadedSegment, fp string) *Package {
	if len(segs) == 0 {
		return nil
	}
	var same []loadedSegment
	for _, l := range segs {
		if l.file.fp == fp {
			same = append(same, l)
		}
	}
	merged := mergeEntries(segs)
	maps.Copy(merged, mergeEntries(same))
	views := candidates(segs)
	p := &Package{Mutants: make(map[string]Entry, len(merged))}
	for key, e := range merged {
		if cleanSurvived(e.Entry) {
			e.Unchecked = e.Doubtful(EntriesOf(views, key))
		}
		p.Mutants[key] = e.Entry
	}
	if len(same) == 0 {
		same = segs
	}
	p.Warnings = newestOf(same).seg.Warnings
	return p
}

// newestOf returns the newest of segs, which must not be empty.
func newestOf(segs []loadedSegment) loadedSegment {
	return slices.MinFunc(segs, func(a, b loadedSegment) int { return newestFirst(a.file, b.file) })
}

// candidates merges segs separately for each package hash (Candidates). The order of segs does not matter.
func candidates(segs []loadedSegment) []FPCandidate {
	segs = slices.SortedFunc(slices.Values(segs), func(a, b loadedSegment) int { return newestFirst(a.file, b.file) })
	byFP := map[string][]loadedSegment{}
	var out []FPCandidate
	for _, l := range segs {
		if byFP[l.file.fp] == nil {
			out = append(out, FPCandidate{FP: l.file.fp, At: l.file.at})
		}
		byFP[l.file.fp] = append(byFP[l.file.fp], l)
	}
	for i := range out {
		segs := byFP[out[i].FP]
		out[i].Mutants = mergeEntries(segs)
		for key, all := range history(segs) {
			if d := hiddenDoubts(all, out[i].Mutants[key]); len(d) > 0 {
				if out[i].Doubts == nil {
					out[i].Doubts = map[string][]CandidateEntry{}
				}
				out[i].Doubts[key] = d
			}
		}
	}
	return out
}

// readFunc reads the segment f of the package that is being loaded. If the uncompressed size is larger than
// limit, it returns errTooLarge, unless limit is negative. If it is larger than what is allowed for any segment,
// nobody can use the segment, which is errInvalid like anything else that is wrong with it.
type readFunc func(f segmentFile, limit int64) (loadedSegment, error)

var (
	errTooLarge = errors.New("the segment is too large")
	errInvalid  = errors.New("not a segment, or that of something else")
)

// chooseFP reads all segments with the package hash fp.
func chooseFP(files []segmentFile, fp string, read readFunc) []loadedSegment {
	var out []loadedSegment
	for _, f := range files {
		if f.fp != fp {
			continue
		}
		if l, err := read(f, -1); err == nil {
			out = append(out, l)
		}
	}
	return out
}

// chooseStage1 reads all segments with the package hash fp, and those of all other hashes that can have a doubt
// about a Survived in them: one that is newer, or for a Survived of the seed, any in the store's own directory. If
// the results are those of the last run, there are none. Of each of these hashes, it reads all segments, because
// what one of them says depends on the others (mergeEntries).
//
// In contrast to stage 2, only their total size is limited, to maxBytes. Reading them is all that stage 1 does, and
// it saves everything else. It returns the gap that the others leave, which only matters for what survived.
func chooseStage1(files []segmentFile, fp string, maxBytes int64, read readFunc) (out []loadedSegment, g gap) {
	out = chooseFP(files, fp, read)
	oldest, seeded := int64(math.MaxInt64), false
	for _, e := range mergeEntries(out) {
		if cleanSurvived(e.Entry) {
			oldest, seeded = min(oldest, e.At), seeded || e.Seed
		}
	}
	matter := map[string]bool{}
	for _, f := range files {
		if f.fp != fp && (f.at >= oldest || seeded && !f.seed) {
			matter[f.fp] = true
		}
	}
	files = slices.DeleteFunc(slices.Clone(files), func(f segmentFile) bool { return !matter[f.fp] })
	for i, f := range files {
		l, err := read(f, maxBytes)
		if errors.Is(err, errTooLarge) {
			return out, gapOf(files[i:])
		}
		if err == nil {
			out = append(out, l)
			maxBytes -= l.size
		}
	}
	return out, gap{}
}

// chooseStage2 reads segments from the newest on, until the next one is one too many: those of other package
// hashes than fp are limited to maxWhole of whole packages and maxPart others, and to maxBytes in total. The
// newest one of a whole package does not count for the size, because without it, most mutants would have no
// previous result. Those that cannot be used do not count at all.
//
// It returns the gap that the others leave. To go on with older ones that would fit would be of no use, because
// all of their entries are in the gap. That is also why those with the hash fp are not read regardless of age.
func chooseStage2(files []segmentFile, fp string, maxBytes int64, read readFunc) (out []loadedSegment, g gap) {
	left := map[bool]int{true: maxWhole, false: maxPart}
	for i, f := range files {
		limited := f.fp != fp
		if limited && left[f.whole] == 0 {
			return out, gapOf(files[i:])
		}
		sized := limited && !(f.whole && left[true] == maxWhole)
		limit := int64(-1)
		if sized {
			limit = maxBytes
		}
		l, err := read(f, limit)
		if errors.Is(err, errTooLarge) {
			return out, gapOf(files[i:])
		}
		if err != nil {
			continue
		}
		out = append(out, l)
		if limited {
			left[f.whole]--
		}
		if sized {
			maxBytes -= l.size
		}
	}
	return out, gap{}
}

// load lists the segments of the package pkgPath, the newest first, and lets choose read some of them. It
// returns those and the list, without the files that cannot be read. cutAt is the time up to which entries do
// not count (cutFile), which the segments no longer have.
//
// If a file cannot be opened, another process may have deleted it after combining it with others into a new one
// (compact), or be about to: on Windows, that looks like a file that is in use. The new one was there before,
// so listing the files again finds it. load does that and calls choose again until all files that cannot be
// opened were already like that before it listed them. If one of them is still in use or gone then, it goes on
// for a while (loadLimit).
//
// complete is false if that did not help. Then there is only the list and no results. A part of them would not
// do, because what is missing could be the doubt about an entry (Entry.Unchecked), or the newer entry that
// contradicts it.
func (s *SegmentStore) load(pkgPath string, choose func([]segmentFile, readFunc) []loadedSegment) (segs []loadedSegment, files []segmentFile, cutAt int64, complete bool) {
	start := time.Now()
	progress := start
	wait := time.Duration(0)
	loaded := map[string]loadedSegment{} // a segment never changes, so it is only read once
	failed := map[string]bool{}
	for {
		files, cutAt, err := s.list(pkgPath)
		missing := map[string]bool{}
		news, busy := false, false
		failure := func(path string, err error) {
			news = news || !failed[path]
			busy = busy || transient(err) || errors.Is(err, fs.ErrNotExist)
			failed[path], missing[path] = true, true
		}
		if err != nil {
			failure("", err)
		}
		segs := choose(files, func(f segmentFile, limit int64) (loadedSegment, error) {
			l, ok := loaded[f.path]
			if !ok {
				file, err := openFile(f.path, wait)
				if err != nil {
					failure(f.path, err)
					return loadedSegment{}, err
				}
				l, err = s.decode(file, f, pkgPath, limit)
				file.Close()
				if err != nil {
					return loadedSegment{}, err
				}
				loaded[f.path] = l
			} else if limit >= 0 && l.size > limit {
				return loadedSegment{}, errTooLarge
			}
			l.seg.drop(cutAt)
			return l, nil
		})
		if len(missing) == 0 || !news && !busy {
			return segs, slices.DeleteFunc(files, func(f segmentFile) bool { return missing[f.path] }), cutAt, true
		}
		now := time.Now()
		if news {
			progress = now
		}
		if now.Sub(progress) > s.loadLimit || now.Sub(start) > maxLoads*s.loadLimit {
			return nil, files, cutAt, false
		}
		wait = openLimit
		time.Sleep(time.Millisecond)
	}
}

// drop removes the entries up to the time cutAt, and what is left of others from that time.
func (seg *segment) drop(cutAt int64) {
	old := func(e storedEntry) bool { return e.At <= cutAt }
	maps.DeleteFunc(seg.Mutants, func(_ string, e storedEntry) bool { return old(e) })
	for key, notes := range seg.Doubts {
		if seg.Doubts[key] = slices.DeleteFunc(notes, old); len(seg.Doubts[key]) == 0 {
			delete(seg.Doubts, key)
		}
	}
}

// openFile opens the file at path for reading. If another program has it open, it waits for no longer than
// about limit.
func openFile(path string, limit time.Duration) (file *os.File, err error) {
	err = retryTransient(limit, func() (err error) {
		file, err = os.Open(path)
		return err
	})
	return file, err
}

// list returns the segments of the package pkgPath in both directories, the newest first, and the time up to
// which entries do not count (cutFile). It leaves out segments that have no others. This time is the same for
// both directories, because an old entry in one of them is no better if the one that spoke against it was in
// the other. A segment that is in both, because one is a copy of the other, is only listed as one of the
// store's own.
//
// It reads each directory twice. If other segments are replaced by a new one (compact) while a directory is
// being read, the new one can be missing because its place was read before it was there, and the others because
// theirs was read after they were gone. The second time, the new one is there. If it is the second time that
// this happens, the others are known from the first, and load notices that they are gone. The same goes for a
// cutFile and the segments that are deleted because of it.
func (s *SegmentStore) list(pkgPath string) (out []segmentFile, cutAt int64, err error) {
	names := map[string]bool{}
	for _, root := range []string{s.dir, s.dir, s.seedDir, s.seedDir} {
		if root == "" {
			continue
		}
		dir := s.packageDir(root, pkgPath)
		entries, dirErr := readDir(dir)
		if dirErr != nil {
			err = dirErr
		}
		for _, e := range entries {
			if c, ok := parseCutName(e.Name()); ok {
				cutAt = max(cutAt, c.at)
			}
			f, ok := parseSegmentName(e.Name())
			if !ok || names[e.Name()] {
				continue
			}
			names[e.Name()] = true
			f.path, f.seed = filepath.Join(dir, e.Name()), root != s.dir
			out = append(out, f)
		}
	}
	out = slices.DeleteFunc(out, func(f segmentFile) bool { return f.at <= cutAt })
	slices.SortFunc(out, newestFirst)
	return out, cutAt, err
}

func newestFirst(a, b segmentFile) int {
	return cmp.Or(cmp.Compare(b.at, a.at), cmp.Compare(b.writer, a.writer), cmp.Compare(a.path, b.path))
}

// decode reads the segment f of the package pkgPath from r (readFunc). An empty pkgPath stands for any
// package that the directory of f can belong to. It never uncompresses more than s.maxFileBytes, because a
// small file can expand to any size.
func (s *SegmentStore) decode(r io.Reader, f segmentFile, pkgPath string, limit int64) (loadedSegment, error) {
	zr, err := gzip.NewReader(r)
	if err != nil {
		return loadedSegment{}, err
	}
	defer zr.Close()
	tooLarge := errTooLarge
	if limit < 0 || limit >= s.maxFileBytes {
		limit, tooLarge = s.maxFileBytes, errInvalid
	}
	b, err := io.ReadAll(io.LimitReader(zr, limit+1))
	if err != nil {
		return loadedSegment{}, err
	}
	if int64(len(b)) > limit {
		return loadedSegment{}, tooLarge
	}
	var seg segment
	if err := json.Unmarshal(b, &seg); err != nil {
		return loadedSegment{}, err
	}
	right := seg.Pkg == pkgPath || pkgPath == "" && packageName(seg.Pkg) == filepath.Base(filepath.Dir(f.path))
	if seg.Format != FormatVersion || seg.Env != s.env || !right ||
		seg.FP != f.fp || seg.At != f.at || seg.Writer != f.writer || seg.Whole != f.whole {
		return loadedSegment{}, errInvalid
	}
	return loadedSegment{file: f, seg: &seg, size: int64(len(b))}, nil
}

// packageDir returns the directory of the package pkgPath under root.
func (s *SegmentStore) packageDir(root, pkgPath string) string {
	return filepath.Join(s.versionDir(root), s.env, packageName(pkgPath))
}

// packageName returns the name of the directory of the package pkgPath. It is a hash, because the package
// path can be too long or contain names that are not allowed on Windows.
func packageName(pkgPath string) string { return identity.Hash(pkgPath)[:16] }

// makeDir creates dir, which is in s.dir, and the .gitignore of s.dir. On Windows, a directory that another
// process is removing (Prune) can be in the way for a moment.
func (s *SegmentStore) makeDir(dir string) error {
	if err := retryTransient(openLimit, func() error { return os.MkdirAll(dir, 0o755) }); err != nil {
		return err
	}
	return writeIgnore(s.dir)
}

// encode returns the contents of the file of seg and their uncompressed size.
func encode(seg *segment) (data []byte, size int64, err error) {
	b, err := json.Marshal(seg)
	if err != nil {
		return nil, 0, err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		return nil, 0, err
	}
	if err := zw.Close(); err != nil {
		return nil, 0, err
	}
	return buf.Bytes(), int64(len(b)), nil
}

// createFile writes data to path, which must not exist. now is the current time. Other processes see either
// nothing or all of it, because it writes to a temporary file and renames it. With sync, this is so even after
// a crash of the system.
func createFile(path string, data []byte, now time.Time, sync bool) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), tmpPattern(now))
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err == nil && sync {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = retryTransient(renameLimit, func() error { return os.Rename(tmp.Name(), path) })
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// dirRemoved reports whether err can mean that another process removed a directory before there was anything in
// it (Prune), or is about to, which is transient. os.MkdirAll returns fs.ErrExist if the directory was there at
// first, but not any more when it looks at what is in the way.
func dirRemoved(err error) bool { return dirRemovedOn(runtime.GOOS, err) }

// dirRemovedOn is dirRemoved for the operating system goos, except that transient is that of this one.
//
// On macOS, creating a file in a directory that is being removed was seen to fail with EINVAL instead of ENOENT.
// EINVAL can also mean that something is wrong for good. So it does not count anywhere else, and on macOS, retry
// returns it when the time is up.
func dirRemovedOn(goos string, err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrExist) || transient(err) ||
		goos == "darwin" && errors.Is(err, syscall.EINVAL)
}

// retryTransient is retry for errors that are transient.
func retryTransient(limit time.Duration, op func() error) error { return retry(limit, transient, op) }

// retry calls op until it succeeds or fails with an error for which again returns false, but for no longer
// than about limit. It waits twice as long after each failure.
func retry(limit time.Duration, again func(error) bool, op func() error) error {
	deadline := time.Now().Add(limit)
	for wait := time.Millisecond; ; wait *= 2 {
		err := op()
		left := time.Until(deadline)
		if err == nil || !again(err) || left <= 0 {
			return err
		}
		time.Sleep(min(wait, left))
	}
}

// segmentName returns the name of a segment file.
func segmentName(fp string, at int64, writer string, whole bool) string {
	kind := "part"
	if whole {
		kind = "full"
	}
	return fmt.Sprintf("%s.%016x.%s.%s.seg", fp, at, writer, kind)
}

// parseSegmentName is the inverse of segmentName. It returns false for any other file, and for the highest
// possible time, because Save could not go past it.
func parseSegmentName(name string) (f segmentFile, ok bool) {
	parts := strings.Split(name, ".")
	if len(parts) != 5 || len(parts[1]) != 16 || len(parts[2]) != 8 || parts[3] != "full" && parts[3] != "part" || parts[4] != "seg" {
		return segmentFile{}, false
	}
	at, err := strconv.ParseInt(parts[1], 16, 64)
	if err != nil || at == math.MaxInt64 || !isHex(parts[0]) || !isHex(parts[1]) || !isHex(parts[2]) {
		return segmentFile{}, false
	}
	return segmentFile{fp: parts[0], at: at, writer: parts[2], whole: parts[3] == "full"}, true
}

// lastUse returns the package hash in the name of a file and the time when that shows that its results were in
// use: when they were written for a segment, and the day of the mark for a mark of Reused. It returns false
// for any other file.
func lastUse(name string) (fp string, t time.Time, ok bool) {
	if f, ok := parseSegmentName(name); ok {
		return f.fp, time.Unix(0, f.at), true
	}
	name, ok = strings.CutSuffix(name, ".use")
	fp, date, _ := strings.Cut(name, ".")
	t, err := time.Parse(dayFormat, date)
	return fp, t, ok && err == nil && isHex(fp)
}

// dayNumber returns the number of the day of t in UTC.
func dayNumber(t time.Time) int64 { return t.Unix() / (24 * 60 * 60) }

// isHex reports whether s consists of lower-case hexadecimal digits, as hashes do, and is not empty.
func isHex(s string) bool { return s != "" && strings.Trim(s, "0123456789abcdef") == "" }
