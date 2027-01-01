package runner

import (
	"context"
	"sync"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
)

// Progress is the progress of Run (Config.Progress). Run writes it, and the side that displays it
// (the CLI) reads it with State. It can be used concurrently. The methods of a nil *Progress do
// nothing. It has no effect on verdicts.
//
// Phases are written by wrapping the calls to the toolchain in progressToolchain (so that the
// evaluation flow of the runner is not touched). The only additions to the runner are the start of
// a package (the loop in Run) and the size and finished count of a batch (runMutants).
type Progress struct {
	mu       sync.Mutex
	start    time.Time
	packages int
	index    int
	seq      int
	pkg      string
	mutants  int
	runs     int
	batch    int
	done     int
	// waiting, killed, and survived are Confirming, Killed, and Survived of ProgressState.
	waiting, killed, survived int
	// active is the number of phases that have started and not finished. last is the order in which
	// each phase was last started. The phase displayed is the most recently started one among those
	// not finished yet (or, if there is none, the most recently started one).
	active  map[string]int
	last    map[string]int
	entered int
	phase   string
	// onChange is called on every state change (with the lock held). It is for tests.
	onChange func(ProgressState)
}

// ProgressState is the state of a Progress at one point in time.
type ProgressState struct {
	Packages int    // number of packages that have mutants to evaluate (after selecting with --since)
	Index    int    // number of the current package (from 1; 0 if none has started)
	Seq      int    // incremented each time a package starts (so that the display notices the change of package)
	Package  string // path of the current package
	Mutants  int    // number of mutants to evaluate in the current package
	// Phase is the current phase of the work (loading, building for coverage, measuring coverage,
	// building, baseline run, recording infection, alone check, or evaluating). It is empty when a
	// package starts and stays empty for packages whose previous results are reused in stage 1.
	Phase string
	// Batch and Done are the size of the current batch (for each test source, the number of mutants
	// to run) and the number of those that have finished.
	Batch, Done int
	// Killed and Survived are the parts of Done that the tests have detected (Killed or Timeout) and not
	// detected. They are provisional: a mutant that has survived can still be detected when its tests are
	// run again with nothing else running, or by the tests of another package (Config.CrossPackage), which are
	// another batch.
	Killed, Survived int
	// Confirming is the number of mutants of the batch that wait for launches with nothing else running, which
	// come one at a time after the others: a test did not pass and has to do the same again, all tests have to
	// be run together, or a pass has to be made again because other tests may be the reason for it.
	Confirming int
	Runs       int           // number of test binary launches with a mutant active (in total)
	Elapsed    time.Duration // time elapsed since NewProgress
}

// NewProgress returns a Progress that starts now.
func NewProgress() *Progress {
	return &Progress{start: time.Now(), active: map[string]int{}, last: map[string]int{}}
}

// State returns the current state.
func (p *Progress) State() ProgressState {
	if p == nil {
		return ProgressState{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state()
}

func (p *Progress) state() ProgressState {
	return ProgressState{Packages: p.packages, Index: p.index, Seq: p.seq, Package: p.pkg, Mutants: p.mutants,
		Phase: p.phase, Batch: p.batch, Done: p.done, Killed: p.killed, Survived: p.survived, Confirming: p.waiting,
		Runs: p.runs, Elapsed: time.Since(p.start)}
}

// update runs f with the lock held and calls onChange.
func (p *Progress) update(f func()) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
	if p.onChange != nil {
		p.onChange(p.state())
	}
}

// begin records the number of packages that have mutants to evaluate.
func (p *Progress) begin(packages int) {
	p.update(func() { p.packages = packages })
}

// startPackage records that the package pkg (with mutants mutants to evaluate) has started. It
// clears the phase and the batch.
func (p *Progress) startPackage(pkg string, mutants int) {
	p.update(func() {
		p.index++
		p.seq++
		p.pkg, p.mutants, p.phase = pkg, mutants, ""
		p.resetBatch(0)
		clear(p.active)
		clear(p.last)
	})
}

// enter records that the phase phase has started. Each call is paired with leave.
func (p *Progress) enter(phase string) {
	p.update(func() {
		p.active[phase]++
		p.entered++
		p.last[phase] = p.entered
		p.phase = phase
	})
}

// leave records that the phase phase has finished. If other phases have not finished yet, the most
// recently started one of them becomes the current phase.
func (p *Progress) leave(phase string) {
	p.update(func() {
		if p.active[phase] > 0 {
			p.active[phase]--
		}
		if p.active[p.phase] > 0 {
			return
		}
		best := 0
		for ph, n := range p.active {
			if n > 0 && p.last[ph] > best {
				best, p.phase = p.last[ph], ph
			}
		}
	})
}

// resetBatch sets the size of the batch to n and clears the counts of its mutants. The caller holds the lock.
func (p *Progress) resetBatch(n int) {
	p.batch, p.done, p.waiting, p.killed, p.survived = n, 0, 0, 0, 0
}

// batchStart records that a batch (n mutants to run) has started.
func (p *Progress) batchStart(n int) {
	p.update(func() {
		p.resetBatch(n)
		p.phase = phaseRun
	})
}

// mutantDone records that one mutant of the batch has finished, and whether a test has detected it.
func (p *Progress) mutantDone(detected bool) {
	p.update(func() {
		p.done++
		if detected {
			p.killed++
		} else {
			p.survived++
		}
	})
}

// mutantRevised records that a test has detected a mutant for which mutantDone said that none had.
func (p *Progress) mutantRevised() {
	p.update(func() {
		p.survived--
		p.killed++
	})
}

// mutantWaits records that a mutant of the batch has started or stopped to wait for launches with nothing else
// running (ProgressState.Confirming).
func (p *Progress) mutantWaits(waits bool) {
	p.update(func() {
		if waits {
			p.waiting++
		} else {
			p.waiting--
		}
	})
}

// launched records one launch of a test binary with a mutant active.
func (p *Progress) launched() {
	p.update(func() { p.runs++ })
}

// Names of the phases.
const (
	phaseLoad     = "loading"
	phaseCoverBld = "building for coverage"
	phaseMeasure  = "measuring coverage"
	phaseBuild    = "building"
	phaseBaseline = "baseline run"
	phaseAlone    = "alone check"
	phaseRecord   = "recording infection"
	phaseRun      = "evaluating"
)

// progressToolchain records the phases of the toolchain calls in Progress. The calls are passed on
// to tc unchanged.
type progressToolchain struct {
	tc toolchain
	p  *Progress
}

// withProgress wraps tc in progressToolchain unless p is nil.
func withProgress(tc toolchain, p *Progress) toolchain {
	if p == nil {
		return tc
	}
	return progressToolchain{tc: tc, p: p}
}

func (t progressToolchain) load(dir string, patterns []string) ([]*instrument.Package, error) {
	t.p.enter(phaseLoad)
	defer t.p.leave(phaseLoad)
	return t.tc.load(dir, patterns)
}

func (t progressToolchain) goEnv(ctx context.Context, dir string, vars ...string) (map[string]string, error) {
	return t.tc.goEnv(ctx, dir, vars...)
}

func (t progressToolchain) listModules(ctx context.Context, dir string) ([]byte, error) {
	return t.tc.listModules(ctx, dir)
}

func (t progressToolchain) listDeps(ctx context.Context, dir string, patterns []string) ([]byte, error) {
	return t.tc.listDeps(ctx, dir, patterns)
}

func (t progressToolchain) buildCover(ctx context.Context, dir, pkgPath string, coverPkgs []string, out string) error {
	t.p.enter(phaseCoverBld)
	defer t.p.leave(phaseCoverBld)
	return t.tc.buildCover(ctx, dir, pkgPath, coverPkgs, out)
}

func (t progressToolchain) buildSwitch(ctx context.Context, dir, pkgPath, overlay string, oldPkgs []string, out string) (string, error) {
	t.p.enter(phaseBuild)
	defer t.p.leave(phaseBuild)
	return t.tc.buildSwitch(ctx, dir, pkgPath, overlay, oldPkgs, out)
}

func (t progressToolchain) measure(ctx context.Context, bin, pkgDir, workDir string, parallel int, quiet func()) (*coverage.Map, error) {
	t.p.enter(phaseMeasure)
	defer t.p.leave(phaseMeasure)
	return t.tc.measure(ctx, bin, pkgDir, workDir, parallel, quiet)
}

func (t progressToolchain) baseline(ctx context.Context, bin, pkgDir, order string, args []string) (time.Duration, error) {
	phase := phaseBaseline
	if len(args) > 0 {
		phase = phaseAlone
	}
	t.p.enter(phase)
	defer t.p.leave(phase)
	return t.tc.baseline(ctx, bin, pkgDir, order, args)
}

func (t progressToolchain) runMutant(ctx context.Context, run mutantRun) (launchResult, error) {
	t.p.launched()
	return t.tc.runMutant(ctx, run)
}

func (t progressToolchain) record(ctx context.Context, bin, pkgDir, test, file, order string, timeout time.Duration) (infections, time.Duration, error) {
	t.p.enter(phaseRecord)
	defer t.p.leave(phaseRecord)
	return t.tc.record(ctx, bin, pkgDir, test, file, order, timeout)
}
