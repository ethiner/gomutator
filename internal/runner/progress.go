package runner

import (
	"context"
	"sync"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
)

// Progress は、Run の進み具合です(Config.Progress)。Run が書き、表示する側(CLI)が State で読みます。並行に
// 使えます。nil の *Progress のメソッドは何もしません。判定には効きません。
//
// 段階は、toolchain の呼び出しを progressToolchain で包んで書きます(runner の判定の流れに手を入れないため)。
// 書き足したのは、パッケージの始まり(Run の繰り返し)と、判定の組の数と終わった数(runMutants)だけです。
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
	// active は、始めてまだ終わっていない段階の数です。last は段階ごとに最後に始めた順番で、表示するのは、
	// まだ終わっていない段階のうち最後に始めたもの(なければ、最後に始めたもの)です。
	active  map[string]int
	last    map[string]int
	entered int
	phase   string
	// onChange は、状態が変わるたびに(ロックを持ったまま)呼びます。テスト用です。
	onChange func(ProgressState)
}

// ProgressState は、Progress のある時点の状態です。
type ProgressState struct {
	Packages int    // 判定するミュータントのあるパッケージの数(--since で選んだあと)
	Index    int    // 今のパッケージの番号(1 から。まだ始めていなければ 0)
	Seq      int    // パッケージを始めるたびに増える数(表示する側が、パッケージの変わり目を知るため)
	Package  string // 今のパッケージのパス
	Mutants  int    // 今のパッケージの判定するミュータントの数
	// Phase は今の作業の段階です(読み込み、カバレッジ用のビルド、カバレッジの測定、ビルド、変異なしの実行、
	// 感染の記録、変異なしの確かめ、判定)。パッケージを始めたときは空で、前回の結果を 1 段目で使い回すパッケージは
	// 空のままです。
	Phase string
	// Batch と Done は、今の判定の組(テスト元ごとに、実行するミュータントの数)と、そのうち終わった数です。
	Batch, Done int
	Runs        int           // ミュータントを有効にしてテストバイナリを起動した回数(全体)
	Elapsed     time.Duration // NewProgress からの経過時間
}

// NewProgress は、今を始まりとする Progress を作ります。
func NewProgress() *Progress {
	return &Progress{start: time.Now(), active: map[string]int{}, last: map[string]int{}}
}

// State は、今の状態を返します。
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
		Phase: p.phase, Batch: p.batch, Done: p.done, Runs: p.runs, Elapsed: time.Since(p.start)}
}

// update は、ロックを持って f を実行し、onChange を呼びます。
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

// begin は、判定するミュータントのあるパッケージの数を書きます。
func (p *Progress) begin(packages int) {
	p.update(func() { p.packages = packages })
}

// startPackage は、パッケージ pkg(判定するミュータント mutants 個)を始めたことを書きます。段階と判定の組は空に戻します。
func (p *Progress) startPackage(pkg string, mutants int) {
	p.update(func() {
		p.index++
		p.seq++
		p.pkg, p.mutants, p.phase, p.batch, p.done = pkg, mutants, "", 0, 0
		clear(p.active)
		clear(p.last)
	})
}

// enter は、段階 phase を始めたことを書きます。leave と組にします。
func (p *Progress) enter(phase string) {
	p.update(func() {
		p.active[phase]++
		p.entered++
		p.last[phase] = p.entered
		p.phase = phase
	})
}

// leave は、段階 phase を終えたことを書きます。まだ終わっていないほかの段階があれば、そのうち最後に始めたものにします。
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

// batchStart は、判定の組(n 個のミュータントを実行する)を始めたことを書きます。
func (p *Progress) batchStart(n int) {
	p.update(func() {
		p.batch, p.done = n, 0
		p.phase = phaseRun
	})
}

// mutantDone は、判定の組のミュータントを 1 つ終えたことを書きます。
func (p *Progress) mutantDone() {
	p.update(func() { p.done++ })
}

// launched は、ミュータントを有効にしてテストバイナリを 1 回起動したことを書きます。
func (p *Progress) launched() {
	p.update(func() { p.runs++ })
}

// 段階の名前です。
const (
	phaseLoad     = "読み込み"
	phaseCoverBld = "カバレッジ用のビルド"
	phaseMeasure  = "カバレッジの測定"
	phaseBuild    = "ビルド"
	phaseBaseline = "変異なしの実行"
	phaseAlone    = "変異なしの確かめ"
	phaseRecord   = "感染の記録"
	phaseRun      = "判定"
)

// progressToolchain は、toolchain の呼び出しの段階を Progress に書きます。呼び出しはそのまま tc に渡します。
type progressToolchain struct {
	tc toolchain
	p  *Progress
}

// withProgress は、p が nil でなければ、tc を progressToolchain で包みます。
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

func (t progressToolchain) goEnv(ctx context.Context, dir string) (map[string]string, error) {
	return t.tc.goEnv(ctx, dir)
}

func (t progressToolchain) listDeps(ctx context.Context, dir string, patterns []string) ([]byte, error) {
	return t.tc.listDeps(ctx, dir, patterns)
}

func (t progressToolchain) buildCover(ctx context.Context, dir, pkgPath string, coverPkgs []string, out string) error {
	t.p.enter(phaseCoverBld)
	defer t.p.leave(phaseCoverBld)
	return t.tc.buildCover(ctx, dir, pkgPath, coverPkgs, out)
}

func (t progressToolchain) buildSwitch(ctx context.Context, dir, pkgPath, overlay, out string) (string, error) {
	t.p.enter(phaseBuild)
	defer t.p.leave(phaseBuild)
	return t.tc.buildSwitch(ctx, dir, pkgPath, overlay, out)
}

func (t progressToolchain) measure(ctx context.Context, bin, pkgDir, workDir string, parallel int) (*coverage.Map, error) {
	t.p.enter(phaseMeasure)
	defer t.p.leave(phaseMeasure)
	return t.tc.measure(ctx, bin, pkgDir, workDir, parallel)
}

func (t progressToolchain) baseline(ctx context.Context, bin, pkgDir string, args []string) (time.Duration, error) {
	phase := phaseBaseline
	if len(args) > 0 {
		phase = phaseAlone
	}
	t.p.enter(phase)
	defer t.p.leave(phase)
	return t.tc.baseline(ctx, bin, pkgDir, args)
}

func (t progressToolchain) runMutant(ctx context.Context, bin, pkgDir string, m instrument.Mutant, args []string, timeout time.Duration) (Status, string, error) {
	t.p.launched()
	return t.tc.runMutant(ctx, bin, pkgDir, m, args, timeout)
}

func (t progressToolchain) record(ctx context.Context, bin, pkgDir, test, file, order string, timeout time.Duration) (infections, time.Duration, error) {
	t.p.enter(phaseRecord)
	defer t.p.leave(phaseRecord)
	return t.tc.record(ctx, bin, pkgDir, test, file, order, timeout)
}
