package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
)

// toolchain は、runner が外のプロセス(go コマンドとテストバイナリ)に頼む処理です。パッケージの読み込みも
// go/packages が go list を起こすので、ここに入れます。
// 判断は持たず、プロセスを起こして結果を返すだけです。テストでは Config.tools で偽の実装に
// 差し替えます。
type toolchain interface {
	// load は、dir を基準に patterns のパッケージを読み込み、型検査します(instrument.Load)。
	load(dir string, patterns []string) ([]*instrument.Package, error)
	// goEnv は、キャッシュの環境のキーに入れる go env の値(goEnvVars)を返します。
	goEnv(ctx context.Context, dir string) (map[string]string, error)
	// listDeps は go list -deps -test -json の出力を返します(depHashes が読む)。
	listDeps(ctx context.Context, dir string, patterns []string) ([]byte, error)
	// buildCover は、パッケージ pkgPath のカバレッジ用のテストバイナリを out に作ります。計測するのは
	// coverPkgs のパッケージです(-coverpkg)。
	buildCover(ctx context.Context, dir, pkgPath string, coverPkgs []string, out string) error
	// buildSwitch は、overlay で pkgPath の切り替え用のテストバイナリを out に作り、go コマンドの出力を返します。
	// コンパイルエラーなどで失敗したときのエラーは errBuildFailed を包みます。
	buildSwitch(ctx context.Context, dir, pkgPath, overlay, out string) (string, error)
	// measure は、カバレッジ用のバイナリ bin でテストを 1 つずつ実行し、テストごとのカバレッジを返します。
	measure(ctx context.Context, bin, pkgDir, workDir string, parallel int) (*coverage.Map, error)
	// baseline は、どのミュータントも有効にせずにテストを 1 回実行し、かかった時間を返します。args が空なら
	// 全テストで、空でなければテストバイナリにその引数(-test.run)を渡します。
	// テストが失敗したときのエラーは errBaselineFailed を包みます。
	baseline(ctx context.Context, bin, pkgDir string, args []string) (time.Duration, error)
	// runMutant は、ミュータント m だけを有効にして、テストバイナリを引数 args で 1 回実行し、判定と、
	// Killed のときは最初に失敗したトップレベルのテストの名前を返します。上限 timeout を過ぎたら Timeout です。
	runMutant(ctx context.Context, bin, pkgDir string, m instrument.Mutant, args []string, timeout time.Duration) (Status, string, error)
	// record は、切り替え用のバイナリ bin で、テスト test だけを記録のモードで 1 回実行し、値が元と変わった
	// (感染した)ミュータントを返します。file は記録を書かせるファイルのパスです(呼び出しごとに違うもの)。
	// テストが落ちたとき、上限 timeout を過ぎたとき、記録を読めないときは nil を返します(呼び出し側は、どの
	// ミュータントにも感染したとみなす)。取り消されたときと、テストバイナリを起動できなかったときはエラーです。
	// 1 回分の結果を返すだけで、回どうしの突き合わせと選び方は runner がします(infection.go)。order は map の
	// range の順です(空は自然の順。passOrders)。かかった時間も返します(通った回の時間を、判定の起動の上限の下限に
	// 使う。testLimit)。
	record(ctx context.Context, bin, pkgDir, test, file, order string, timeout time.Duration) (infections, time.Duration, error)
}

// infections は、テスト 1 つを記録のモードで 1 回実行したときに、値が元と変わった(感染した)ミュータントです。
type infections interface {
	infects(m instrument.Mutant) bool
	// reachedMap は、その回で、包んだ map の range に来たか(記録のファイルの map の行)を返します。
	reachedMap() bool
}

// realToolchain は、本物の go コマンドとテストバイナリを起動します。
type realToolchain struct{}

func (realToolchain) load(dir string, patterns []string) ([]*instrument.Package, error) {
	return instrument.Load(dir, patterns)
}

// goEnvVars は、環境のキーに入れる go env の変数です。GOWORK は go.work のパスで、runner がその中身も入れます。
var goEnvVars = []string{"GOVERSION", "GOOS", "GOARCH", "GOFLAGS", "CGO_ENABLED", "GOEXPERIMENT", "GOWORK"}

func (realToolchain) goEnv(ctx context.Context, dir string) (map[string]string, error) {
	cmd := exec.CommandContext(ctx, "go", append([]string{"env", "-json"}, goEnvVars...)...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go env を実行できませんでした: %w", err)
	}
	var vars map[string]string
	if err := json.Unmarshal(out, &vars); err != nil {
		return nil, fmt.Errorf("go env の出力を読めません: %w", err)
	}
	return vars, nil
}

func (realToolchain) listDeps(ctx context.Context, dir string, patterns []string) ([]byte, error) {
	args := append([]string{"list", "-deps", "-test",
		"-json=ImportPath,Dir,Standard,Module,Match,GoFiles,TestGoFiles,XTestGoFiles,CgoFiles,CFiles,CXXFiles,MFiles,HFiles,FFiles,SFiles,SwigFiles,SwigCXXFiles,SysoFiles,EmbedFiles,TestEmbedFiles,XTestEmbedFiles,Deps"}, patterns...)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list で依存を調べられませんでした: %w\n%s", err, stderr.String())
	}
	return out, nil
}

func (realToolchain) buildCover(ctx context.Context, dir, pkgPath string, coverPkgs []string, out string) error {
	return coverage.Build(ctx, dir, pkgPath, coverPkgs, out, environ(-1))
}

func (realToolchain) buildSwitch(ctx context.Context, dir, pkgPath, overlay, out string) (string, error) {
	return Build(ctx, dir, pkgPath, overlay, out)
}

func (realToolchain) measure(ctx context.Context, bin, pkgDir, workDir string, parallel int) (*coverage.Map, error) {
	return coverage.Measure(ctx, bin, pkgDir, workDir, environ(-1), parallel)
}

func (realToolchain) baseline(ctx context.Context, bin, pkgDir string, args []string) (time.Duration, error) {
	return Baseline(ctx, bin, pkgDir, args...)
}

func (realToolchain) record(ctx context.Context, bin, pkgDir, test, file, order string, timeout time.Duration) (infections, time.Duration, error) {
	return recordTest(ctx, bin, pkgDir, test, file, order, timeout)
}

func (realToolchain) runMutant(ctx context.Context, bin, pkgDir string, m instrument.Mutant, args []string, timeout time.Duration) (Status, string, error) {
	return execTest(ctx, bin, pkgDir, args, environ(m.ID), timeout)
}
