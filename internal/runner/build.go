package runner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ethiner/gomutator/internal/instrument"
)

// maxBuilds is the maximum number of times the switch binary is built in one Run. It keeps the
// search for the offending mutation sites from going on forever.
const maxBuilds = 200

// reasonBisect is the reason given when a mutation site found by bisection is excluded.
const reasonBisect = "found by bisection to be a mutation site that breaks the build (the error positions did not identify it)"

// builder builds the switch test binary. If the build fails, it excludes the offending mutation
// sites (Site) and tries again.
//
//  1. Exclude the mutation sites that contain the positions of the errors (line and column in the
//     transformed files)
//  2. If the positions do not identify a site, narrow down the cause by building with half of the
//     mutation sites at a time (bisection)
//
// If the build fails even with no mutation sites embedded and only the runtime file added, the
// mutants are not the cause, so it stops with an error without searching. However, if map ranges
// are still wrapped (to vary the map order while recording), it removes all the wrappers and tries
// again (they are not mutants, so they cannot be excluded as sites). In that case, the mutation
// sites that this call excluded based on error positions are restored (so that sites containing the
// position of an error caused by a wrapper are not left as CompileError).
//
// The same goes for any call that ends with an error: it does not show that the sites it excluded are the
// cause, and the caller may go on without the binary.
type builder struct {
	dir      string // directory in which to run the go command
	tmp      string
	in       *instrument.Instrumenter
	excluded map[int]string // Site.ID of each excluded mutation site → reason
	tc       toolchain

	out     *instrument.Output // contents of the current overlay
	overlay string             // path of the current overlay.json
	gen     int                // number of writes (each goes to a new directory)
	builds  int
	// linkedOld holds the results of oldPkgs, by the package whose test binary is built.
	linkedOld map[string][]string
	// mapWarnings holds the warnings about removing the wrappers of map ranges (the runner adds
	// them to the report).
	mapWarnings []string
	// mapDrops is the number of times the wrappers of map ranges were removed for good (binaries
	// built before that still contain the removed wrappers; testSource.mapDrops).
	mapDrops int
}

// mapRangeBuildWarning is the warning for when the build failed because of the wrappers of map
// ranges and all of them were removed.
func mapRangeBuildWarning(pkgPath string) string {
	return fmt.Sprintf("%s: the test binary could not be built with map ranges wrapped, so it was built without wrapping the map ranges of any package"+
		" (infection recording runs that vary the map order are then the same as the natural order)", pkgPath)
}

// regenerate creates a new overlay in which all mutation sites that are not excluded are embedded.
func (b *builder) regenerate() error {
	out, path, err := b.write(func(s *instrument.Site) bool {
		_, ex := b.excluded[s.ID]
		return !ex
	})
	if err != nil {
		return err
	}
	b.out, b.overlay = out, path
	return nil
}

// write writes an overlay in which only the mutation sites selected by include are embedded to a
// new directory.
func (b *builder) write(include func(*instrument.Site) bool) (*instrument.Output, string, error) {
	b.gen++
	out, err := b.in.Write(filepath.Join(b.tmp, "src", strconv.Itoa(b.gen)), include)
	if err != nil {
		return nil, "", err
	}
	path := filepath.Join(b.tmp, fmt.Sprintf("overlay-%d.json", b.gen))
	if err := instrument.WriteOverlay(path, out.Overlay); err != nil {
		return nil, "", err
	}
	return out, path, nil
}

// tryBuild builds once. On a compile error, ok is false and err is nil.
func (b *builder) tryBuild(ctx context.Context, pkgPath, overlay, bin string) (ok bool, output string, err error) {
	if b.builds >= maxBuilds {
		return false, "", fmt.Errorf("stopping because the limit on the number of builds (%d) was reached", maxBuilds)
	}
	oldPkgs, err := b.oldPkgs(ctx, pkgPath)
	if err != nil {
		return false, "", err
	}
	b.builds++
	output, err = b.tc.buildSwitch(ctx, b.dir, pkgPath, overlay, oldPkgs, bin)
	if errors.Is(err, errBuildFailed) {
		return false, output, nil
	}
	return err == nil, output, err
}

// oldPkgs returns the packages to compile with instrument.RuntimeLang in the test binary of pkgPath:
// those of instrument.Instrumenter.OldPackages that it contains. The overlay has the mutants of all
// loaded packages, so these can also be packages of other modules that only pkgPath or its tests import,
// with or without --cross-package.
//
// The dependencies are looked up (once for each pkgPath) only if there are such packages at all. A
// binary without any of them is built like those of a run that has none.
func (b *builder) oldPkgs(ctx context.Context, pkgPath string) ([]string, error) {
	if linked, ok := b.linkedOld[pkgPath]; ok {
		return linked, nil
	}
	if b.linkedOld == nil {
		b.linkedOld = map[string][]string{}
	}
	old := b.in.OldPackages()
	if len(old) == 0 {
		b.linkedOld[pkgPath] = nil
		return nil, nil
	}
	out, err := b.tc.listDeps(ctx, b.dir, []string{pkgPath})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	listed, err := parseListed(out)
	if err != nil {
		return nil, err
	}
	test, ok := listed[pkgPath+".test"]
	if !ok {
		return nil, fmt.Errorf("%s: go list does not list its test binary", pkgPath)
	}
	inBinary := map[string]bool{}
	for _, d := range test.Deps {
		inBinary[stripVariant(d)] = true
	}
	linked := slices.DeleteFunc(old, func(p string) bool { return !inBinary[p] })
	b.linkedOld[pkgPath] = linked
	return linked, nil
}

// build builds the switch test binary of package pkgPath into bin. If the build fails, it excludes
// the offending mutation sites and tries again until it succeeds. If it returns an error, no mutation
// site is excluded that was not before.
func (b *builder) build(ctx context.Context, pkgPath, bin string) (err error) {
	var added []int // mutation sites excluded by this call
	// The overlay has to go back together with excluded. If it lacked sites that are not excluded, the next
	// build would succeed, and their mutants would be Survived without being in the binary. The files of an
	// overlay never change, so there is nothing to write that could fail (as after a cancellation).
	out, overlay := b.out, b.overlay
	defer func() {
		if err == nil {
			return
		}
		for _, id := range added {
			delete(b.excluded, id)
		}
		b.out, b.overlay = out, overlay
	}()
	for {
		ok, output, err := b.tryBuild(ctx, pkgPath, b.overlay, bin)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if found := b.attribute(output); len(found) > 0 {
			for id, msg := range found {
				b.excluded[id] = msg
				added = append(added, id)
			}
			if err := b.regenerate(); err != nil {
				return err
			}
			continue
		}

		// The positions did not identify a site. First check whether the mutants are the cause at
		// all.
		trial := bin + ".trial" + filepath.Ext(bin)
		test := func(sites []*instrument.Site) (bool, error) {
			set := map[*instrument.Site]bool{}
			for _, s := range sites {
				set[s] = true
			}
			_, overlay, err := b.write(func(s *instrument.Site) bool { return set[s] })
			if err != nil {
				return false, err
			}
			ok, _, err := b.tryBuild(ctx, pkgPath, overlay, trial)
			return ok, err
		}
		ok, err = test(nil)
		if err != nil {
			return err
		}
		if !ok {
			if restore := b.in.DropMapRanges(""); restore != nil {
				for _, id := range added {
					delete(b.excluded, id)
				}
				added = nil
				if err := b.regenerate(); err != nil {
					restore() // the overlay still has the wrappers
					return err
				}
				out, overlay = b.out, b.overlay
				b.mapDrops++
				b.mapWarnings = append(b.mapWarnings, mapRangeBuildWarning(pkgPath))
				continue
			}
			return fmt.Errorf("%s: the build fails even with no mutants embedded and only the runtime file (%s) added. "+
				"Check that no identifier in the test files starts with %s\n%s",
				pkgPath, instrument.RuntimeFileName, "_gomutator_", output)
		}
		var cands []*instrument.Site
		for _, s := range b.in.Sites {
			if _, ex := b.excluded[s.ID]; !ex {
				cands = append(cands, s)
			}
		}
		bad, err := bisect(cands, test)
		if err != nil {
			return err
		}
		if len(bad) == 0 {
			// The build failed with everything embedded, but succeeded when tried again.
			return fmt.Errorf("%s: the test binary failed to build, but the mutation site that causes it could not be identified\n%s", pkgPath, output)
		}
		for _, s := range bad {
			b.excluded[s.ID] = reasonBisect
			added = append(added, s.ID)
		}
		if err := b.regenerate(); err != nil {
			return err
		}
	}
}

// errorLineRE matches an error line of the compiler ("path:line:column: message"). Absolute paths
// on Windows contain a colon, so everything up to .go: is taken as the path.
var errorLineRE = regexp.MustCompile(`^(.+?\.go):(\d+):(\d+): (.+)$`)

// attribute reads the positions of the errors from the build output and returns the mutation sites
// that contain them (those not excluded yet) and the first error message.
func (b *builder) attribute(output string) map[int]string {
	found := map[int]string{}
	for _, line := range strings.Split(output, "\n") {
		m := errorLineRE.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil {
			continue
		}
		path := m[1]
		if !filepath.IsAbs(path) {
			path = filepath.Join(b.dir, path)
		}
		ln, _ := strconv.Atoi(m[2])
		col, _ := strconv.Atoi(m[3])
		s := b.out.SiteAt(path, ln, col)
		if s == nil {
			continue
		}
		if _, ex := b.excluded[s.ID]; ex {
			continue
		}
		if _, dup := found[s.ID]; !dup {
			found[s.ID] = m[4]
		}
	}
	return found
}

// bisect narrows down the items that make ok(items) false by trying half of them at a time. It
// assumes that ok(empty) is true (only the items can cause a failure). It returns nil if ok(items)
// is true.
//
// If both halves succeed on their own but fail together, the whole range is taken as the cause.
func bisect[T any](items []T, ok func([]T) (bool, error)) ([]T, error) {
	good, err := ok(items)
	if err != nil || good {
		return nil, err
	}
	return findBad(items, ok)
}

// findBad looks for the cause when ok(items) is known to be false.
func findBad[T any](items []T, ok func([]T) (bool, error)) ([]T, error) {
	if len(items) <= 1 {
		return items, nil
	}
	mid := len(items) / 2
	left, right := items[:mid:mid], items[mid:]
	okL, err := ok(left)
	if err != nil {
		return nil, err
	}
	okR, err := ok(right)
	if err != nil {
		return nil, err
	}
	if okL && okR {
		return items, nil
	}
	var bad []T
	if !okL {
		b, err := findBad(left, ok)
		if err != nil {
			return nil, err
		}
		bad = append(bad, b...)
	}
	if !okR {
		b, err := findBad(right, ok)
		if err != nil {
			return nil, err
		}
		bad = append(bad, b...)
	}
	return bad, nil
}
