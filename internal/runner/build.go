package runner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/ethiner/gomutator/internal/instrument"
)

// maxBuilds is the maximum number of times the switch binary is built in one Run. It keeps the
// search for the offending mutation sites from going on forever.
const maxBuilds = 200

// reasonBisect is the reason given when a mutation site found by bisection is excluded.
const reasonBisect = "エラーの位置から特定できなかったので、二分探索で、ビルドを失敗させる変異の場所と特定しました"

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
	return fmt.Sprintf("%s のテストバイナリは、map の range を包むとビルドできなかったので、どのパッケージの map の range も包まずにビルドしました"+
		"(感染の記録で map の順を変える回は、自然の順と同じになります)", pkgPath)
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
		return false, "", fmt.Errorf("ビルドの回数が上限(%d 回)に達したので止めます", maxBuilds)
	}
	b.builds++
	output, err = b.tc.buildSwitch(ctx, b.dir, pkgPath, overlay, bin)
	if errors.Is(err, errBuildFailed) {
		return false, output, nil
	}
	return err == nil, output, err
}

// build builds the switch test binary of package pkgPath into bin. If the build fails, it excludes
// the offending mutation sites and tries again until it succeeds.
func (b *builder) build(ctx context.Context, pkgPath, bin string) error {
	var added []int // mutation sites excluded by this call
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
		if !ok && b.in.DropMapRanges("") != nil {
			b.mapDrops++
			for _, id := range added {
				delete(b.excluded, id)
			}
			added = nil
			b.mapWarnings = append(b.mapWarnings, mapRangeBuildWarning(pkgPath))
			if err := b.regenerate(); err != nil {
				return err
			}
			continue
		}
		if !ok {
			return fmt.Errorf("%s: ミュータントを 1 つも埋め込まず、ランタイムファイル(%s)を足しただけでもビルドが失敗します。"+
				"テストファイルの識別子が %s で始まっていないか、go.mod の go が 1.18 以上かを確かめてください\n%s",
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
			return fmt.Errorf("%s のテストバイナリのビルドが失敗しましたが、原因の変異の場所を特定できませんでした\n%s", pkgPath, output)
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
