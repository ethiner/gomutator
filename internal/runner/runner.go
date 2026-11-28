package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/diff"
	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/mutators"
	"github.com/ethiner/gomutator/internal/proctree"
)

// Status はミュータントの判定です。
type Status int

const (
	Killed       Status = iota // テストが失敗した
	Survived                   // テストがすべて通った
	Timeout                    // 時間切れ
	NoCoverage                 // 通るテストがないので実行しなかった
	CompileError               // 埋め込むとビルドできないので外した(スコアに含めない)
)

func (s Status) String() string {
	switch s {
	case Killed:
		return "Killed"
	case Survived:
		return "Survived"
	case Timeout:
		return "Timeout"
	case NoCoverage:
		return "NoCoverage"
	case CompileError:
		return "CompileError"
	}
	return "Unknown"
}

// MutantResult は 1 つのミュータントの判定結果です。
type MutantResult struct {
	instrument.Mutant
	Status Status
	// Tests は実行したテストです。AllTests が true なら、パッケージの全テストを実行しました
	// (ミュータントの位置がカバレッジの計測対象でなく、通るテストがわからなかったとき)。
	Tests    []string
	AllTests bool
	// Reason は CompileError のとき、外した理由(コンパイラのメッセージなど)です。
	Reason string
	// KilledBy は Killed のとき、失敗したトップレベルのテストです。わからなければ空です。
	KilledBy string
	// Reused は、実行せずに前回の結果を使ったことを表します。
	Reused bool

	testHashes map[string]string // 判定したときの Tests の各テストのハッシュ(キャッシュに保存する)
	// limit と defaultLimit は、判定したときの上限と既定の上限です(Timeout のときにキャッシュに保存する)。
	limit, defaultLimit time.Duration
}

// Config は Run の設定です。
type Config struct {
	Dir      string   // パッケージのパターンを解釈する基準のディレクトリ
	Patterns []string // 対象パッケージのパターン。空なら ./...
	// Timeout はミュータント 1 つの実行の上限です。0 なら、変異なしの実行時間から決めます。
	Timeout time.Duration
	// Parallel は同時に実行するテストバイナリの数です。ミュータントの実行とカバレッジの測定の両方に効きます。
	// 0 なら DefaultParallel です。
	Parallel int
	// CacheDir は前回の結果(スナップショット)を置くディレクトリです。空ならキャッシュを使いません。
	CacheDir string
	// NoReuse は、前回の結果を使わずに全部やり直します。今回の結果は CacheDir に保存し直します
	// (今回対象にしなかったパッケージの記録は残します)。
	NoReuse bool
	// Mutators は使う mutator の名前です(mutators.All の中から。大文字と小文字は区別しない)。
	// nil ならすべてを使います。nil でなければ mutators.Select で確かめます(空ならエラー)。
	// 一部だけを使うときは、--since と同じく、前回の記録にキーごとに併合して保存します。
	Mutators []string
	// Since が空でなければ、その ref と HEAD の共通の祖先から作業ツリーまでの変更範囲と
	// 交差するミュータントだけを判定して報告します(internal/diff)。
	Since string
	// ToolVersion は gomutator のバージョンです。変わったらキャッシュをすべて無効にします。
	ToolVersion string

	// tools は go コマンドとテストバイナリの代わりです(テストで偽の実装に差し替える)。
	// nil なら本物を使います(toolchain.go)。
	tools toolchain
}

// Report は Run の結果です。
type Report struct {
	Results []MutantResult
	// Builds はミュータントを埋め込んだテストバイナリをビルドした回数です。
	// ビルドが失敗して原因の変異の場所を探したときの、やり直しや二分探索のビルドも含みます。
	Builds      int
	CoverBuilds int // カバレッジ用のテストバイナリをビルドした回数
	TestRuns    int // ミュータントを判定するためにテストバイナリを起動した回数
	Reused      int // 前回の結果を使ったミュータントの数
	// Total は、--since で絞り込む前のミュータントの数です。Since は --since の値です。
	Total int
	Since string
	// Warnings は、止めずに続けたが利用者に知らせたいことです(先頭に「警告: 」は付けません)。
	Warnings []string
}

// isolatedFailureWarning は、単独で実行すると失敗するテストがあったときの警告です。
func isolatedFailureWarning(pkgPath string, tests []string) string {
	return fmt.Sprintf("%s のテスト %s は、単独で実行すると失敗しました。テストどうしが依存しているかもしれないので、このパッケージのミュータントはすべて全テストで判定します",
		pkgPath, strings.Join(tests, "、"))
}

// Count は status の判定になったミュータントの数を返します。
func (r *Report) Count(status Status) int {
	n := 0
	for _, m := range r.Results {
		if m.Status == status {
			n++
		}
	}
	return n
}

// Score は、検出できたミュータント(Killed と Timeout)の割合を百分率で返します。分母の scored は
// Killed、Survived、Timeout、NoCoverage の数で、CompileError は含めません。scored が 0 なら score は 0 です。
func (r *Report) Score() (score float64, detected, scored int) {
	detected = r.Count(Killed) + r.Count(Timeout)
	scored = detected + r.Count(Survived) + r.Count(NoCoverage)
	if scored > 0 {
		// 先に 100 を掛けてから割る。割ってから掛けると、29/100 が 28.999… のようにずれる。
		score = float64(detected*100) / float64(scored)
	}
	return score, detected, scored
}

// MaxDefaultParallel は、並列の既定(DefaultParallel)の上限です。
const MaxDefaultParallel = 6

// DefaultParallel は、Config.Parallel が 0 のときに同時に実行するテストバイナリの数です。
// CPU の数 numCPU の半分で、MaxDefaultParallel を超えず、1 を下回りません。
//
// 時間切れの上限は、変異なしの実行を 1 本だけで測った時間から決まります。同時に動かす数が多いと、
// 1 本が上限を超えるほど遅くなり、終わるはずのミュータントが Timeout になります。
func DefaultParallel(numCPU int) int {
	return max(1, min(numCPU/2, MaxDefaultParallel))
}

// Run は対象パッケージの全ミュータントを埋め込み、パッケージごとにテストバイナリを 1 回だけ
// ビルドして、ミュータントごとに実行します。
func Run(ctx context.Context, cfg Config) (*Report, error) {
	patterns := cfg.Patterns
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	dir, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return nil, err
	}
	if cfg.Parallel <= 0 {
		cfg.Parallel = DefaultParallel(runtime.NumCPU())
	}
	tc := cfg.tools
	if tc == nil {
		tc = realToolchain{}
	}
	// キャッシュに使う go env と go list -deps -test は、パッケージの読み込みの結果を使わないので、
	// 読み込みと同時に走らせる。
	var envJob *job[string]
	var depJob *job[depSums]
	if cfg.CacheDir != "" {
		envJob = start(ctx, func(ctx context.Context) (string, error) { return tc.goEnv(ctx, dir) })
		defer envJob.stop()
		depJob = start(ctx, func(ctx context.Context) (depSums, error) {
			code, tests, err := depHashes(ctx, tc, dir, patterns)
			return depSums{code, tests}, err
		})
		defer depJob.stop()
	}
	pkgs, err := instrument.Load(dir, patterns)
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "gomutator-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	var use []string // nil ならすべて
	if cfg.Mutators != nil {
		if use, err = mutators.Select(cfg.Mutators); err != nil {
			return nil, err
		}
		if len(use) == len(mutators.All) {
			use = nil
		}
	}
	in, err := instrument.New(pkgs, instrument.Options{Mutators: use})
	if err != nil {
		return nil, err
	}
	b := &builder{dir: dir, tmp: tmp, in: in, excluded: map[int]string{}, tc: tc}
	if err := b.regenerate(); err != nil {
		return nil, err
	}

	rep := &Report{Total: len(in.Mutants), Since: cfg.Since}

	// キャッシュ。保存先が空なら使わない。
	var snap *cache.Snapshot
	var fps map[string]string
	var testHashes map[string]map[string]string
	if cfg.CacheDir != "" {
		tool, err := cache.ToolID()
		if err != nil {
			// gomutator が変わったかどうかわからないので、前回の結果を使わず、保存もしない。
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("gomutator の実行ファイルを読めないので、前回の結果を使わず、今回の結果も保存しません: %v", err))
		} else {
			var goMods []string
			for _, p := range pkgs {
				if p.GoMod != "" {
					goMods = append(goMods, p.GoMod)
				}
			}
			goEnv, err := envJob.wait()
			if err != nil {
				return nil, err
			}
			deps, err := depJob.wait()
			if err != nil {
				return nil, err
			}
			env, err := cache.EnvKey(goEnv, goMods, cfg.ToolVersion, tool)
			if err != nil {
				return nil, err
			}
			// NoReuse のときも読んでおく。判定には使わないが、今回対象にしないパッケージの記録を
			// 保存のときに消さないため。
			snap = cache.Load(filepath.Join(cfg.CacheDir, cache.FileName), env)
			if fps, testHashes, err = fingerprints(deps.code, deps.tests, pkgs, env); err != nil {
				return nil, err
			}
		}
	}

	// --since: 変更範囲と交差するミュータントだけを判定する。
	selected := in.Mutants
	if cfg.Since != "" {
		changes, err := diff.Changed(ctx, dir, cfg.Since)
		if err != nil {
			return nil, err
		}
		selected = nil
		for _, m := range in.Mutants {
			if changes.Intersects(m.File, m.StartLine, m.EndLine) {
				selected = append(selected, m)
			}
		}
	}
	byPkg := map[string][]instrument.Mutant{}
	for _, m := range selected {
		byPkg[m.PkgPath] = append(byPkg[m.PkgPath], m)
	}
	// 一部のミュータントしか判定しないパッケージ。キャッシュには前回の記録にキーごとに併合して保存し、
	// 判定しなかった記録には今回のパッケージのハッシュを付けない(付けると、次の全体の実行で、
	// 判定していないものまで 1 段目で使い回すため)。
	partial := map[string]bool{}
	if use != nil {
		// 使わなかった mutator のミュータントは、作っていないだけで、判定していない。
		for pkg := range byPkg {
			partial[pkg] = true
		}
	}
	if len(selected) < len(in.Mutants) {
		chosen := map[int]bool{}
		for _, m := range selected {
			chosen[m.ID] = true
		}
		for _, m := range in.Mutants {
			if !chosen[m.ID] && len(byPkg[m.PkgPath]) > 0 {
				partial[m.PkgPath] = true
			}
		}
	}
	pkgWarnings := map[string][]string{}
	for i, p := range pkgs {
		mutants := byPkg[p.PkgPath]
		if len(mutants) == 0 {
			continue
		}
		var prev *cache.Package
		if snap != nil {
			if !cfg.NoReuse {
				prev = snap.Packages[p.PkgPath]
			}
		}

		// 1 段目: 判定するミュータントがすべて、今回と同じパッケージのハッシュで判定済みなら、
		// 何も実行せずに全部使い回す。--since で一部だけを判定したあとでも使える。
		if prev != nil {
			if results, ok := reuseAll(mutants, prev, b.excluded, fps[p.PkgPath], cfg.Timeout); ok {
				rep.Results = append(rep.Results, results...)
				rep.Warnings = append(rep.Warnings, prev.Warnings...)
				pkgWarnings[p.PkgPath] = prev.Warnings
				continue
			}
		}

		pr := pkgRun{rep: rep, b: b, tc: tc, cfg: cfg, dir: dir, tmp: tmp, index: i, p: p, mutants: mutants, prev: prev, testHashes: testHashes[p.PkgPath]}
		results, warnings, err := pr.run(ctx)
		if err != nil {
			return nil, err
		}
		rep.Results = append(rep.Results, results...)
		rep.Warnings = append(rep.Warnings, warnings...)
		pkgWarnings[p.PkgPath] = warnings
	}
	// 外した変異の場所のミュータントは、実行したかどうかによらず CompileError にする。
	// (テストのないパッケージの場所が、それを import するパッケージのビルドで外れることがある)
	for i := range rep.Results {
		if reason, ok := b.excluded[rep.Results[i].Site]; ok {
			r := &rep.Results[i]
			r.Status, r.Reason, r.Tests, r.AllTests, r.Reused, r.KilledBy = CompileError, reason, nil, false, false, ""
		}
	}
	if snap != nil {
		saveSnapshot(snap, rep.Results, pkgWarnings, fps, partial)
		if err := snap.Save(filepath.Join(cfg.CacheDir, cache.FileName)); err != nil {
			return nil, fmt.Errorf("キャッシュを保存できませんでした: %w", err)
		}
	}
	rep.Builds = b.builds
	for _, r := range rep.Results {
		if r.Reused {
			rep.Reused++
		}
	}
	sort.SliceStable(rep.Results, func(i, j int) bool {
		a, b := rep.Results[i], rep.Results[j]
		if a.Pos.Filename != b.Pos.Filename {
			return a.Pos.Filename < b.Pos.Filename
		}
		return a.ID < b.ID
	})
	return rep, nil
}

func hasTestFiles(dir string) bool {
	m, _ := filepath.Glob(filepath.Join(dir, "*_test.go"))
	return len(m) > 0
}

// errBuildFailed は、go test -c がコンパイルエラーなどで失敗したことを表します。
var errBuildFailed = errors.New("ビルドが失敗しました")

// Build は overlay を使って、パッケージ pkgPath のテストバイナリを out に作ります。
// go コマンドの出力を返します。ビルドが失敗したときのエラーは errBuildFailed を包みます。
func Build(ctx context.Context, dir, pkgPath, overlay, out string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-o", out, "-overlay="+overlay, pkgPath)
	cmd.Dir = dir
	cmd.Env = environ(-1)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return buf.String(), ctx.Err()
	case errors.As(err, &exitErr):
		return buf.String(), fmt.Errorf("%s: %w(%v)", pkgPath, errBuildFailed, err)
	case err != nil:
		return buf.String(), fmt.Errorf("go コマンドを実行できませんでした: %w", err)
	}
	if _, err := os.Stat(out); err != nil {
		return buf.String(), fmt.Errorf("%s のテストバイナリが作られませんでした\n%s", pkgPath, buf.String())
	}
	return buf.String(), nil
}

// errBaselineFailed は、変異なしの実行でテストが失敗したことを表します。
var errBaselineFailed = errors.New("変異なしでテストが失敗しました。先にテストを直してください")

// Baseline は、どのミュータントも有効にせずにテストを実行し、通ることを確かめます。
// かかった時間を返します。
func Baseline(ctx context.Context, bin, pkgDir string) (time.Duration, error) {
	start := time.Now()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Dir = pkgDir
	cmd.Env = environ(-1)
	out, err := proctree.CombinedOutput(cmd)
	if err != nil {
		return 0, fmt.Errorf("%w: %v\n%s", errBaselineFailed, err, out)
	}
	return time.Since(start), nil
}

// maxRunPattern は -test.run に渡す正規表現の長さの上限です。Windows のコマンドラインは
// 32767 文字までなので、余裕をみて、これを超えるときは全テストを実行します。
const maxRunPattern = 16 << 10

// selectTests は、ミュータント m を判定するために実行するテストを決めます。
func selectTests(m instrument.Mutant, cov *coverage.Map) MutantResult {
	r := MutantResult{Mutant: m}
	if len(cov.Tests) == 0 {
		r.Status = NoCoverage
		return r
	}
	if len(cov.Failed) > 0 {
		// カバレッジを信用できないので、NoCoverage にもせず、全テストで判定する。
		r.Tests, r.AllTests = cov.Tests, true
		return r
	}
	tests, known := cov.TestsFor(m.File, m.Pos.Line, m.Pos.Column)
	switch {
	case !known:
		r.Tests, r.AllTests = cov.Tests, true
	case len(tests) == 0:
		r.Status = NoCoverage
	default:
		r.Tests = tests
	}
	return r
}

// runsAll は、ミュータント r の実行で全テストを動かすかを返します。正規表現が maxRunPattern を
// 超えるときも、全テストを動かします。
func runsAll(r *MutantResult) bool {
	return r.AllTests || len(coverage.RunPattern(r.Tests)) > maxRunPattern
}

// runMutants は、results のうち添字が toRun にあるものを実行し、Status と KilledBy を埋めます。
// results[i].Tests と AllTests は selectTests で、上限の limit は前もって決めておきます。
func runMutants(ctx context.Context, tc toolchain, bin, pkgDir string, results []MutantResult, toRun []int, parallel int) error {
	errs := make([]error, len(toRun))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for j, i := range toRun {
		r := &results[i]
		args := []string{"-test.failfast"}
		if !runsAll(r) {
			args = append(args, "-test.run="+coverage.RunPattern(r.Tests))
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			r.Status, r.KilledBy, errs[j] = tc.runMutant(ctx, bin, pkgDir, r.Mutant, args, r.limit)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// execTest はテストバイナリを 1 回実行して判定します。Killed のときは、出力の
// 「--- FAIL: 名前」の行から、最初に失敗したトップレベルのテストの名前も返します。
//
// 時間切れのときも普通に終わったときも、テストが起動した孫プロセスまで止めます(proctree)。
func execTest(ctx context.Context, bin, dir string, args, env []string, timeout time.Duration) (Status, string, error) {
	if err := ctx.Err(); err != nil {
		return 0, "", err
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	// 出力は貯めず、失敗したテストの名前だけを拾う。
	fw := &failWatcher{}
	cmd.Stdout = fw
	cmd.Stderr = fw
	err := proctree.Run(cmd)
	switch {
	case ctx.Err() != nil:
		return 0, "", ctx.Err()
	case tctx.Err() != nil:
		return Timeout, "", nil
	case err == nil:
		return Survived, "", nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return Killed, fw.name(), nil
	}
	return 0, "", fmt.Errorf("テストバイナリを実行できませんでした: %w", err)
}

// failWatcher は、テストの出力から行頭の「--- FAIL: 名前 (時間)」を探し、最初の名前を覚えます。
// 字下げのある行はサブテストなので見ません。
type failWatcher struct {
	mu      sync.Mutex
	partial []byte
	first   string
}

func (w *failWatcher) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.first != "" {
		return len(p), nil
	}
	w.partial = append(w.partial, p...)
	for {
		i := bytes.IndexByte(w.partial, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(w.partial[:i]), "\r")
		w.partial = w.partial[i+1:]
		if rest, ok := strings.CutPrefix(line, "--- FAIL: "); ok {
			name, _, _ := strings.Cut(rest, " ")
			w.first = name
			w.partial = nil
			break
		}
	}
	// 改行のない長い出力をためこまない。
	if len(w.partial) > 64<<10 {
		w.partial = nil
	}
	return len(p), nil
}

func (w *failWatcher) name() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.first
}

// environ は親の環境変数から GOMUTATOR_ACTIVE を除き、id が 0 以上ならその ID を設定して返します。
// Windows では環境変数の名前の大文字と小文字を区別しないので、比べるときも区別しません。
func environ(id int) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(name, instrument.EnvActive) {
			continue
		}
		env = append(env, kv)
	}
	if id >= 0 {
		env = append(env, instrument.EnvActive+"="+strconv.Itoa(id))
	}
	return env
}
