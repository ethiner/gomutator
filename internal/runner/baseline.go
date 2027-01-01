package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// listingStage is the stage of measure that runs the test binary, as named in coverFailureWarning.
const listingStage = "listing the tests"

// measure builds the coverage binary of the test source s and runs its tests one at a time to
// measure their coverage. It does so only once per Run. If the build or the listing of the tests
// fails (go or the test binary exited with a nonzero code), it remembers this in s.covErr and
// s.covWarning and from then on returns the same error without trying again. If the run was
// canceled or a process could not be started, it returns the error without remembering it (as in
// baseline, so that this is not mistaken for a failure and the test source is not dropped). quiet is
// passed to coverage.Measure.
func (e *runEnv) measure(ctx context.Context, s *testSource, quiet func()) error {
	if s.cov != nil {
		return nil
	}
	if s.covErr != nil {
		return s.covErr
	}
	failed := func(err error, stage string) error {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && ctx.Err() == nil {
			if stage == listingStage {
				// The test binary ran with no mutant active and failed.
				err = &BaselineError{err}
			}
			s.covErr = err
			s.covWarning = coverFailureWarning(s.path, stage)
		}
		return err
	}
	bin := s.binPath(e.tmp, "cover.")
	e.rep.CoverBuilds++
	if err := e.tc.buildCover(ctx, e.dir, s.path, coverPkgs(s.links, e.patterns, cmp.Or(e.cfg.coverPkgLimit, maxCoverPkg)), bin); err != nil {
		return failed(err, "building for coverage")
	}
	cov, err := e.tc.measure(ctx, bin, s.dir, filepath.Join(e.tmp, "cover", strconv.Itoa(s.index)), e.cfg.Parallel, quiet)
	if err != nil {
		// Tests that fail when run one at a time go into Failed and are not an error. The only
		// error with a nonzero exit code is a failure to list the tests (-test.list).
		return failed(fmt.Errorf("%s: %w", s.path, err), listingStage)
	}
	s.cov = cov
	if len(cov.Failed) > 0 {
		s.warnings = append(s.warnings, isolatedFailureWarning(s.path, cov.Failed))
	}
	for _, t := range cov.Retried {
		s.warnings = append(s.warnings, coverRetryWarning(s.path, t))
	}
	return nil
}

// baseline runs all tests with no mutant active, using the switch binary of the test source s (which
// must have been built). It does so only once per Run. If a test fails (the test binary exited with a
// nonzero code), it runs them once more, because the failure may have nothing to do with the code:
// an earlier launch that was stopped may have left something behind, for example. If they fail
// again, it checks whether the wrappers of map ranges are the cause (unwrapMapRanges). If that is
// not the case either, it remembers the failure in s.baselineErr and s.baselineWarning and from then
// on returns the same error without trying again. If the run was canceled or the test binary could
// not be launched, it returns the error without remembering it (so that this is not mistaken for a
// test failure and results without the test source are not saved).
func (e *runEnv) baseline(ctx context.Context, s *testSource) error {
	if s.baselined {
		return nil
	}
	if s.baselineErr != nil {
		return s.baselineErr
	}
	took, err := e.runBaseline(ctx, s)
	if err != nil && s.baselineErr != nil {
		s.baselineErr, s.baselineWarning = nil, ""
		if took, err = e.runBaseline(ctx, s); err == nil {
			s.behavior("").discarded++
		} else if s.baselineErr != nil {
			took, err = e.unwrapMapRanges(ctx, s, err)
		}
	}
	if err != nil {
		return err
	}
	s.took, s.baselined = took, true
	return nil
}

// unwrapMapRanges checks whether the wrappers of map ranges (which vary the map order while
// recording) are the cause when the baseline run of the test source s failed (failed). It removes
// the wrappers in the package of s, rebuilds the binary of s, and runs the tests again. If they
// still fail, it removes the wrappers in all packages and tries once more (the binary of s also
// contains the wrappers of the other packages that s links). Even if there are no wrappers to
// remove, if the binary of s was built before wrappers were removed for another test source
// (s.mapDrops), it is rebuilt with the current overlay and tried again.
//
// If the tests pass without the wrappers, it runs the original binary with the wrappers once more,
// and only if that fails again does it take the wrappers to be the cause, leave them removed, and
// add a warning. If the original binary passes too, the failure had nothing to do with the wrappers,
// so it restores the wrappers and the binary, and the tests count as passed, as they do if the
// second run passes (baseline). If there are no wrappers to remove, or if the tests fail without
// them too, it returns the error of the failed run (s.baselineErr and s.baselineWarning are those of
// the last run). If the tests fail without the wrappers too, the wrappers are not the cause, so it
// restores the removed wrappers and the binary of s (so that the wrappers of packages built later do
// not stay silently removed).
//
// On cancellation, on failure to launch the test binary, and on failure to write the overlay or to
// build, it restores the wrappers and the binary, clears s.baselineErr and s.baselineWarning, and
// returns the error (if this were remembered as a test failure, run would report results without the
// tests of s that fail alone). The wrappers can affect tests that count allocations, as with
// AllocsPerRun, and tests that look at the name of the calling function (the body of a wrapped
// range becomes a function).
func (e *runEnv) unwrapMapRanges(ctx context.Context, s *testSource, failed error) (time.Duration, error) {
	if e.b == nil || e.b.in == nil {
		return 0, failed
	}
	orig, origDrops := s.bin, s.mapDrops
	var restores []func()
	undo := func() error {
		s.bin, s.mapDrops = orig, origDrops
		if len(restores) == 0 {
			return nil
		}
		for _, r := range restores {
			r()
		}
		restores = nil
		return e.b.regenerate()
	}
	abort := func(err error) (time.Duration, error) {
		err = errors.Join(err, undo())
		s.baselineErr, s.baselineWarning = nil, ""
		return 0, err
	}
	for i, pkg := range []string{s.path, ""} {
		restore := e.b.in.DropMapRanges(pkg)
		if restore != nil {
			restores = append(restores, restore)
			if err := e.b.regenerate(); err != nil {
				return abort(err)
			}
		} else if pkg != "" || s.mapDrops == e.b.mapDrops {
			continue
		}
		bin := s.binPath(e.tmp, "nomap"+strconv.Itoa(i))
		if err := e.b.build(ctx, s.path, bin); err != nil {
			return abort(err)
		}
		s.bin, s.baselineErr, s.baselineWarning = bin, nil, ""
		took, err := e.runBaseline(ctx, s)
		if err != nil {
			if s.baselineErr == nil {
				return abort(err) // canceled or failed to launch
			}
			failed = err
			continue
		}
		// Check with the original, wrapped binary that the wrappers are the cause.
		s.bin = orig
		if took, err := e.runBaseline(ctx, s); err == nil {
			if err := undo(); err != nil {
				return abort(err)
			}
			s.behavior("").discarded++
			return took, nil
		} else if s.baselineErr == nil {
			return abort(err)
		}
		// The recordings and alone checks made with the wrapped binary may have failed because of
		// the wrappers, so discard them (they are made again when needed).
		s.bin, s.baselineErr, s.baselineWarning, s.rec, s.alone, s.aloneTook, s.aloneOrders = bin, nil, "", nil, nil, nil, nil
		if restore != nil {
			e.b.mapDrops++
		}
		s.mapDrops = e.b.mapDrops
		e.b.mapWarnings = append(e.b.mapWarnings, mapRangeBaselineWarning(s.path, pkg))
		return took, nil
	}
	if err := undo(); err != nil {
		return abort(err)
	}
	return 0, failed
}

// runBaseline performs one baseline run. If a test fails, it remembers this in s.baselineErr and
// s.baselineWarning (cancellation and failure to launch are not remembered; see baseline).
func (e *runEnv) runBaseline(ctx context.Context, s *testSource) (time.Duration, error) {
	took, err := e.tc.baseline(ctx, s.bin, s.dir, orderNatural, nil)
	var exitErr *exec.ExitError
	if errors.Is(err, errBaselineFailed) && errors.As(err, &exitErr) && ctx.Err() == nil {
		fw := &failWatcher{}
		fmt.Fprintln(fw, err.Error())
		failed, _ := fw.names()
		s.baselineErr = &BaselineError{fmt.Errorf("%s: %w", s.path, err)}
		s.baselineWarning = baselineFailureWarning(s.path, failed)
		return 0, s.baselineErr
	}
	if err != nil {
		return 0, fmt.Errorf("%s: %w", s.path, err)
	}
	return took, nil
}
