package cache

import (
	"path/filepath"
	"slices"
)

// compactThreshold is how many segments with the same package hash the store's own directory may have
// before they are combined into one.
const compactThreshold = 5

// compact combines the segments of h, which are in the store's own directory, into a new one and deletes
// them, if there are still enough of them that can be read. An empty pkgPath stands for the package that the
// directory belongs to. It returns the number of segments that were combined and how many bytes are gained,
// which is negative if they cannot be deleted, and updates h.
//
// Whatever is looked up afterwards is the same as before (combine). Other processes can go on reading and
// writing: the new segment is complete before the first of the old ones is deleted, a reader that misses
// one of these lists the files again (load), and only segments whose entries are in the new one are
// deleted. If two processes combine the same segments, there are two with the same entries, or one of
// them has fewer. Neither matters, because each entry has its time and writer.
//
// Nothing has changed if there is an error. Segments that cannot be deleted are left for the next time.
func (s *SegmentStore) compact(h *hashFiles, pkgPath string) (merged int, freed int64, err error) {
	var in []loadedSegment
	for _, f := range h.segs {
		f := f.segmentFile
		file, err := openFile(f.path, openLimit)
		if err != nil {
			continue
		}
		l, err := s.decode(file, f, pkgPath, -1)
		file.Close()
		if err == nil {
			l.seg.drop(h.cutAt)
			in, pkgPath = append(in, l), l.seg.Pkg
		}
	}
	if len(in) < s.compactAt {
		return 0, 0, nil
	}
	seg, ok := combine(in)
	if !ok {
		return 0, 0, nil
	}
	data, size, err := encode(seg)
	if err != nil || size > s.maxFileBytes {
		return 0, 0, err // nobody could read one that is too large
	}
	f := segmentFile{fp: seg.FP, at: seg.At, writer: seg.Writer, whole: seg.Whole}
	f.path = filepath.Join(h.dir, segmentName(f.fp, f.at, f.writer, f.whole))
	if err := createFile(f.path, data, s.now(), true); err != nil {
		return 0, 0, err
	}
	// If the caller does not know about one of the old segments, it does not know about the new one either.
	// Save then finds the doubts in it, also those that the caller did know about, which costs no more than
	// another evaluation.
	if !slices.ContainsFunc(in, func(l loadedSegment) bool { return !s.seen[l.file.path] }) {
		s.seen[f.path] = true
	}
	freed = -int64(len(data))
	for _, l := range in {
		if n, err := remove(l.file.path); err == nil {
			freed += n
			h.segs = slices.DeleteFunc(h.segs, func(old storedSegment) bool { return old.path == l.file.path })
		}
	}
	h.segs = append(h.segs, storedSegment{f, int64(len(data))})
	return len(in), freed, nil
}

// combine returns a segment, with a new writer, that can replace segs, which have the same package hash. It
// returns false if there is none.
//
//   - Each mutant has its newest entry, as when reading (mergeEntries), with its own time and writer. With
//     those of the new segment, it could win over newer results in the seed or in a segment that another
//     process is writing.
//   - The time is that of the newest segment and not the current one, because it says how old the results
//     are: the order of FPCandidate, the choice of stage 2 (chooseStage2), and Prune depend on it.
//   - The warnings are those of the newest segment, whether it is of the whole package or not, because
//     that is what mergePackage returns.
//   - Whole is set if it is for any of segs.
//   - Doubts keeps the tests of the Unchecked entries that a newer one replaces. Reading ignores them, but a
//     run that has not seen these entries has to take over the doubts (unseenDoubts).
//
// Two entries of a mutant with the same package hash have the same ScopeHash, because the package hash
// covers the code. Otherwise, one entry could not stand for both (heldBack), so there is no result.
func combine(segs []loadedSegment) (out *segment, ok bool) {
	newest := newestOf(segs)
	out = &segment{
		Format:   FormatVersion,
		Env:      newest.seg.Env,
		Pkg:      newest.seg.Pkg,
		FP:       newest.file.fp,
		At:       newest.file.at,
		Writer:   newWriter(),
		Warnings: newest.seg.Warnings,
		Mutants:  map[string]storedEntry{},
		Doubts:   map[string][]string{},
	}
	// The time is that of one of segs, so the name would be too if the writer was the same.
	for slices.ContainsFunc(segs, func(l loadedSegment) bool { return l.file.writer == out.Writer }) {
		out.Writer = newWriter()
	}
	for key, e := range mergeEntries(segs) {
		out.Mutants[key] = storedEntry{Entry: e.Entry, At: e.At, Writer: e.Writer}
	}
	for _, l := range segs {
		out.Whole = out.Whole || l.file.whole
		for key, e := range l.seg.Mutants {
			if e.ScopeHash != out.Mutants[key].ScopeHash {
				return nil, false
			}
			out.Doubts[key] = append(append(out.Doubts[key], e.Unchecked...), l.seg.Doubts[key]...)
		}
	}
	for key, tests := range out.Doubts {
		tests = slices.DeleteFunc(tests, func(t string) bool { return slices.Contains(out.Mutants[key].Unchecked, t) })
		slices.Sort(tests)
		if out.Doubts[key] = slices.Compact(tests); len(tests) == 0 {
			delete(out.Doubts, key)
		}
	}
	return out, true
}
