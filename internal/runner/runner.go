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

	"github.com/ethiner/gomutator/internal/instrument"
)

// Status はミュータントの判定です。
type Status int

const (
	Killed   Status = iota // テストが失敗した
	Survived               // テストがすべて通った
	Timeout                // 時間切れ
)

func (s Status) String() string {
	switch s {
	case Killed:
		return "Killed"
	case Survived:
		return "Survived"
	case Timeout:
		return "Timeout"
	}
	return "Unknown"
}

// MutantResult は 1 つのミュータントの判定結果です。
type MutantResult struct {
	instrument.Mutant
	Status Status
}

// Config は Run の設定です。
type Config struct {
	Dir      string   // パッケージのパターンを解釈する基準のディレクトリ
	Patterns []string // 対象パッケージのパターン。空なら ./...
	// Timeout はミュータント 1 つの実行の上限です。0 なら、変異なしの実行時間から決めます。
	Timeout time.Duration
	// Parallel は同時に実行するミュータントの数です。0 なら CPU の数です。
	Parallel int
}

// Report は Run の結果です。
type Report struct {
	Results []MutantResult
	Builds  int      // go test -c を実行した回数
	Skipped []string // テストファイルがないので実行しなかったパッケージ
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

	ins, err := instrument.Instrument(pkgs, filepath.Join(tmp, "src"))
	if err != nil {
		return nil, err
	}
	overlay := filepath.Join(tmp, "overlay.json")
	if err := instrument.WriteOverlay(overlay, ins.Overlay); err != nil {
		return nil, err
	}

	byPkg := map[string][]instrument.Mutant{}
	for _, m := range ins.Mutants {
		byPkg[m.PkgPath] = append(byPkg[m.PkgPath], m)
	}
	rep := &Report{}
	for i, p := range pkgs {
		mutants := byPkg[p.PkgPath]
		if len(mutants) == 0 {
			continue
		}
		if !hasTestFiles(p.Dir) {
			rep.Skipped = append(rep.Skipped, p.PkgPath)
			continue
		}
		bin := filepath.Join(tmp, "bin", fmt.Sprintf("p%d.test", i))
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		rep.Builds++
		if err := Build(ctx, dir, p.PkgPath, overlay, bin); err != nil {
			return nil, err
		}
		took, err := Baseline(ctx, bin, p.Dir)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.PkgPath, err)
		}
		timeout := cfg.Timeout
		if timeout == 0 {
			timeout = 3*took + 5*time.Second
		}
		results, err := runMutants(ctx, bin, p.Dir, mutants, timeout, cfg.Parallel)
		if err != nil {
			return nil, err
		}
		rep.Results = append(rep.Results, results...)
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

// Build は overlay を使って、パッケージ pkgPath のテストバイナリを out に作ります。
func Build(ctx context.Context, dir, pkgPath, overlay, out string) error {
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-o", out, "-overlay="+overlay, pkgPath)
	cmd.Dir = dir
	cmd.Env = environ(-1)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s のテストバイナリをビルドできませんでした: %w\n%s", pkgPath, err, buf.String())
	}
	if _, err := os.Stat(out); err != nil {
		return fmt.Errorf("%s のテストバイナリが作られませんでした\n%s", pkgPath, buf.String())
	}
	return nil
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

func runMutants(ctx context.Context, bin, pkgDir string, mutants []instrument.Mutant, timeout time.Duration, parallel int) ([]MutantResult, error) {
	if parallel <= 0 {
		parallel = runtime.NumCPU()
	}
	results := make([]MutantResult, len(mutants))
	errs := make([]error, len(mutants))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, m := range mutants {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			st, err := execTest(ctx, bin, pkgDir, []string{"-test.failfast"}, environ(m.ID), timeout)
			results[i] = MutantResult{Mutant: m, Status: st}
			errs[i] = err
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return results, nil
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
