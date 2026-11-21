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

	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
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
}

// Config は Run の設定です。
type Config struct {
	Dir      string   // パッケージのパターンを解釈する基準のディレクトリ
	Patterns []string // 対象パッケージのパターン。空なら ./...
	// Timeout はミュータント 1 つの実行の上限です。0 なら、変異なしの実行時間から決めます。
	Timeout time.Duration
	// Parallel は同時に実行するミュータントの数です。0 なら CPU の数です。
	Parallel int

	// 以下はビルドが失敗したときの処理をテストするためのものです。
	noResultTypeCheck bool // 結果の型が bool でない比較も埋め込む(ビルドが失敗する)
	noAttribute       bool // エラーの位置から比較を特定せず、二分探索だけで探す
}

// Report は Run の結果です。
type Report struct {
	Results []MutantResult
	// Builds はミュータントを埋め込んだテストバイナリをビルドした回数です。
	// ビルドが失敗して原因の比較を探したときの、やり直しや二分探索のビルドも含みます。
	Builds      int
	CoverBuilds int // カバレッジ用のテストバイナリをビルドした回数
	TestRuns    int // ミュータントを判定するためにテストバイナリを起動した回数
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
	pkgs, err := instrument.Load(dir, patterns)
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "gomutator-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	in, err := instrument.New(pkgs, instrument.Options{NoResultTypeCheck: cfg.noResultTypeCheck})
	if err != nil {
		return nil, err
	}
	b := &builder{dir: dir, tmp: tmp, in: in, excluded: map[int]string{}, noAttribute: cfg.noAttribute}
	// 型検査で包めないとわかった比較は、最初から外して CompileError にする。
	for _, s := range in.Sites {
		if s.Unwrappable != "" {
			b.excluded[s.ID] = s.Unwrappable
		}
	}
	if err := b.regenerate(); err != nil {
		return nil, err
	}

	byPkg := map[string][]instrument.Mutant{}
	for _, m := range in.Mutants {
		byPkg[m.PkgPath] = append(byPkg[m.PkgPath], m)
	}
	rep := &Report{}
	for i, p := range pkgs {
		mutants := byPkg[p.PkgPath]
		if len(mutants) == 0 {
			continue
		}
		if !hasTestFiles(p.Dir) {
			// テストがないので、どのミュータントにも通るテストがない。
			for _, m := range mutants {
				rep.Results = append(rep.Results, MutantResult{Mutant: m, Status: NoCoverage})
			}
			continue
		}
		bin := filepath.Join(tmp, "bin", fmt.Sprintf("p%d.test", i))
		covBin := filepath.Join(tmp, "bin", fmt.Sprintf("p%d.cover.test", i))
		if runtime.GOOS == "windows" {
			bin += ".exe"
			covBin += ".exe"
		}
		if err := b.build(ctx, p.PkgPath, bin); err != nil {
			return nil, err
		}
		took, err := Baseline(ctx, bin, p.Dir)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.PkgPath, err)
		}
		rep.CoverBuilds++
		if err := coverage.Build(ctx, dir, p.PkgPath, covBin, environ(-1)); err != nil {
			return nil, err
		}
		cov, err := coverage.Measure(ctx, covBin, p.Dir, p.PkgPath, filepath.Join(tmp, "cover", strconv.Itoa(i)), environ(-1), cfg.Parallel)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.PkgPath, err)
		}
		if len(cov.Failed) > 0 {
			rep.Warnings = append(rep.Warnings, isolatedFailureWarning(p.PkgPath, cov.Failed))
		}
		timeout := cfg.Timeout
		if timeout == 0 {
			timeout = 3*took + 5*time.Second
		}
		results, runs, err := runMutants(ctx, bin, p.Dir, mutants, cov, b.excluded, timeout, cfg.Parallel)
		if err != nil {
			return nil, err
		}
		rep.TestRuns += runs
		rep.Results = append(rep.Results, results...)
	}
	// 外した比較のミュータントは、実行したかどうかによらず CompileError にする。
	// (テストのないパッケージの比較が、それを import するパッケージのビルドで外れることがある)
	for i := range rep.Results {
		if reason, ok := b.excluded[rep.Results[i].Site]; ok {
			r := &rep.Results[i]
			r.Status, r.Reason, r.Tests, r.AllTests = CompileError, reason, nil, false
		}
	}
	rep.Builds = b.builds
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

// Baseline は、どのミュータントも有効にせずにテストを実行し、通ることを確かめます。
// かかった時間を返します。
func Baseline(ctx context.Context, bin, pkgDir string) (time.Duration, error) {
	start := time.Now()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Dir = pkgDir
	cmd.Env = environ(-1)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("変異なしでテストが失敗しました。先にテストを直してください: %w\n%s", err, out)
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

// runMutants は通るテストのあるミュータントを実行し、判定とテストバイナリの起動回数を返します。
// excluded にある比較のミュータントは実行せず、CompileError にします。
func runMutants(ctx context.Context, bin, pkgDir string, mutants []instrument.Mutant, cov *coverage.Map, excluded map[int]string, timeout time.Duration, parallel int) ([]MutantResult, int, error) {
	if parallel <= 0 {
		parallel = runtime.NumCPU()
	}
	results := make([]MutantResult, len(mutants))
	errs := make([]error, len(mutants))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	runs := 0
	for i, m := range mutants {
		if reason, ok := excluded[m.Site]; ok {
			results[i] = MutantResult{Mutant: m, Status: CompileError, Reason: reason}
			continue
		}
		results[i] = selectTests(m, cov)
		if results[i].Status == NoCoverage {
			continue
		}
		args := []string{"-test.failfast"}
		if p := coverage.RunPattern(results[i].Tests); !results[i].AllTests && len(p) <= maxRunPattern {
			args = append(args, "-test.run="+p)
		}
		runs++
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			results[i].Status, errs[i] = execTest(ctx, bin, pkgDir, args, environ(m.ID), timeout)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, 0, err
	}
	return results, runs, nil
}

// execTest はテストバイナリを 1 回実行して判定します。
//
// 時間切れのときは exec.CommandContext がプロセスを終了させます(Windows では TerminateProcess)。
// テストが起動した孫プロセスまでは終了させません。WaitDelay を付けているので、
// 孫プロセスが出力を握ったままでも待ち続けることはありません。
func execTest(ctx context.Context, bin, dir string, args, env []string, timeout time.Duration) (Status, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.WaitDelay = time.Second
	// 出力は判定に使わないので捨てる。
	cmd.Stdout = nil
	cmd.Stderr = nil
	err := cmd.Run()
	switch {
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case tctx.Err() != nil:
		return Timeout, nil
	case err == nil:
		return Survived, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return Killed, nil
	}
	return 0, fmt.Errorf("テストバイナリを実行できませんでした: %w", err)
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
