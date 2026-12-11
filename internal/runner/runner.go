package runner

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	Ignored                    // ソースの注釈(//gomutator:ignore)で止めたか、--skip-calls で外した(スコアに含めない。キャッシュに残さない)
	Pending                    // Config.DryRun で、判定せずに一覧だけを出した(スコアに含めない)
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
	case Ignored:
		return "Ignored"
	case Pending:
		return "Pending"
	}
	return "Unknown"
}

// MutantResult は 1 つのミュータントの判定結果です。
type MutantResult struct {
	instrument.Mutant
	Status Status
	// Tests は判定に使うテストです。このパッケージのテストは名前だけ、ほかのパッケージのテスト
	// (Config.CrossPackage)は「パッケージパス.テスト名」で、テスト元の順(このパッケージが先)に並べます(TestID)。
	// AllTests が true なら、どのテスト元も全テストを実行しました(ミュータントの位置がカバレッジの計測対象でなく、
	// 通るテストがわからなかったときや、テスト元に単独で失敗するテストがあったとき)。
	Tests    []string
	AllTests bool
	// Reason は CompileError のとき、外した理由(コンパイラのメッセージなど)です。注釈で止めた Ignored のときは、
	// 注釈に書いた理由です。
	Reason string
	// SkippedCall は、--skip-calls(Config.SkipCalls)で外した呼び出しの文の Ignored のとき、その呼び出し先です
	// (log.Println、log/slog.Logger.Info のように、パターンと同じ形)。注釈で止めたものは空です。
	SkippedCall string
	// KilledBy は Killed のとき、失敗したトップレベルのテストです(Tests と同じ形)。わからなければ空です。
	KilledBy string
	// Reused は、実行せずに前回の結果を使ったことを表します。
	Reused bool
	// Narrowed は、通るテスト(Tests)の一部を、記録で値が変わらなかった(感染しなかった)ので実行せずに判定した
	// ことを表します(Killed、Survived、Timeout)。Uninfected は Survived のとき、記録でどのテストも感染しなかった
	// ことを表します(遅いテストは実行せず、速いテストは実行して通った。速いテストだけなら Narrowed でない)。通るテストは
	// あるが、記録した実行では、どのテストでも値が元と変わらなかった、ということです(値を変える入力がテストにないか、
	// その式が評価されていないかもしれない。記録しなかった実行で値が変わらないとは
	// 限らない)。
	Narrowed, Uninfected bool
	// noInfection は、感染で選ばない回(Config.NoInfection)に判定したことです(Survived ならキャッシュに残す)。
	noInfection bool
	// together は、どれかのテスト元で、全テストを 1 つのプロセスで一緒に実行して判定したことです(cache.Entry.Together)。
	together bool

	units      []runUnit         // 実行するときの、テスト元ごとのテスト(Tests と同じ順)
	testHashes map[string]string // 判定したときの Tests の各テストのハッシュ(キャッシュに保存する)
	// limit と defaultLimit は、Timeout のとき、時間切れになった起動の上限と既定の上限です(キャッシュに保存する。
	// 使い回した Timeout は記録の値)。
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
	// CrossPackage は、各ミュータントを、そのパッケージのテストに加えて、今回の対象のうちそのパッケージを
	// リンクするほかのパッケージのテスト(テストファイルだけのパッケージを含む)でも判定します。
	// false なら、そのパッケージのテストだけで判定します。
	CrossPackage bool
	// CrossUncovered は、CrossPackage のとき、ほかのテスト元で判定するのを、自分のパッケージのテストが通らない
	// ミュータント(フラグなしなら NoCoverage になるもの)だけにします(速い範囲。CLI の --cross-package=uncovered)。
	// false(既定)なら、自分のパッケージのテストが通るミュータント(自分のテストで生き残ったもの)も、ほかのテスト元の
	// テストで判定します(全部の範囲。CLI の --cross-package と --cross-package=all)。
	CrossUncovered bool
	// NoInfection は、感染で選ばずに、通るテストをすべて実行します(前の方式。比べるときと、問題を切り分けるとき用)。
	// 記録で絞って出した判定(Narrowed)の前回の結果は、1 段目でも 2 段目でも使いません。
	NoInfection bool
	// DryRun は、ミュータントを作って --since で選ぶところまでで止め、判定するミュータントを Pending として返します
	// (CLI の --dry-run)。読み込みと型検査(go/packages は中で go list を起こし、cgo のパッケージでは C コンパイラも
	// 動き得る)のほかは、go env、依存のハッシュのための go list、ビルド、テストのどれも起こさず、キャッシュも読み書き
	// しません。そのため、Pending の数は、前回の結果で使い回せるものも含んだ数です。
	DryRun bool
	// ExcludeFiles は、ミュータントを作らないファイルのパターンです(CLI の --exclude-files。書き方は fileExcluder)。
	// キャッシュのキーに入れず、併合もしません。
	ExcludeFiles []string
	// Progress が nil でなければ、進み具合を書きます(CLI の表示が読む)。判定には効きません。
	Progress *Progress
	// SkipCalls は、STMT で消さない呼び出しのパターンです(CLI の --skip-calls。mutators.ExpandSkipCalls で広げた
	// もの)。nil ならどれも外しません(既定の mutators.DefaultSkipCalls は CLI が渡す)。キャッシュのキーに入れず、
	// 併合もしません。
	SkipCalls []string

	// tools は go コマンドとテストバイナリの代わりです(テストで偽の実装に差し替える)。
	// nil なら本物を使います(toolchain.go)。
	tools toolchain
	// coverPkgLimit は、-coverpkg に渡す値の長さの上限です(coverPkgs)。0 なら maxCoverPkg です
	// (テストで小さくする)。
	coverPkgLimit int
	// aloneTimeout は、変異なしの単独の確かめ 1 回の上限です(checkAlone)。0 ならカバレッジの測定で測った時間から
	// 決めます(recordTimeout。テストと verify の検査で、止まらないテストを短く止めるために小さくする)。
	aloneTimeout time.Duration
	// keepFast は、記録で感染しなくても外さないテストの時間の上限です(plan)。0 なら fastTestLimit、負なら外さない
	// テストを作りません(本物の go のテストで、外す道を確かめるために切る)。
	keepFast time.Duration
}

// Report は Run の結果です。
type Report struct {
	Results []MutantResult
	// Builds はミュータントを埋め込んだテストバイナリをビルドした回数です。
	// ビルドが失敗して原因の変異の場所を探したときの、やり直しや二分探索のビルドも含みます。
	Builds      int
	CoverBuilds int // カバレッジ用のテストバイナリをビルドした回数
	TestRuns    int // ミュータントを有効にしてテストバイナリを起動した回数(テスト 1 本ずつの実行ごとに 1 回。感染の記録と、単独の確かめの起動は入れない)
	RecordRuns  int // 感染を記録するためにテストバイナリを起動した回数(テストごとに 2 回か 4 回。recordPasses と、順を変えた回を省く skipOrder。包みを外して記録し直したテストは、その分も数える)
	RecordSkips int // 記録で省いた map の順を変えた回の数(自然の順の 2 回で、包んだ map の range に来なかったテストの 2 回)
	AloneChecks int // テストを変異なしで単独に確かめるためにテストバイナリを起動した回数(記録が取れなかったテストと、--no-infection で使うテスト。テストごとに 1 回)
	Reused      int // 前回の結果を使ったミュータントの数
	// Total は、--since で絞り込む前のミュータントの数です。Since は --since の値です。
	Total int
	Since string
	// DryRun は、Config.DryRun の実行(判定せずに一覧だけを出した)ことです。
	DryRun bool
	// ExcludedFiles と ExcludedMutants は、--exclude-files(Config.ExcludeFiles)で外したファイルの数と、そこに作るはず
	// だったミュータントの数です(Total にも Results にも入らない)。--since のときは、変更範囲と交差するミュータントと、
	// そのファイルだけを数えます。
	ExcludedFiles   int
	ExcludedMutants int
	// Warnings は、止めずに続けたが利用者に知らせたいことです(先頭に「警告: 」は付けません)。
	Warnings []string
}

// isolatedFailureWarning は、テスト元 pkgPath に、カバレッジの測定で単独で実行すると失敗し、測定のあとの確かめ直しでも
// 失敗したテスト(coverage.Map.Failed)があったときの警告です。
// cross(Config.CrossPackage)なら、そのテストはほかのパッケージの判定にも使うので、文を変えます。
func isolatedFailureWarning(pkgPath string, tests []string, cross bool) string {
	if cross {
		return fmt.Sprintf("%s のテスト %s は、単独で実行すると失敗しました。テストどうしが依存しているかもしれないので、このパッケージのテストを使うミュータントはすべて、このパッケージの全テストを 1 つのプロセスで一緒に実行して判定します(ほかのパッケージのテストのように 1 本ずつ単独で実行しないので、Killed の意味が、全テストを一緒に実行して落ちる、になります)",
			pkgPath, strings.Join(tests, "、"))
	}
	return fmt.Sprintf("%s のテスト %s は、単独で実行すると失敗しました。テストどうしが依存しているかもしれないので、このパッケージのミュータントはすべて、全テストを 1 つのプロセスで一緒に実行して判定します(ほかのパッケージのようにテストを 1 本ずつ単独で実行しないので、Killed の意味が、全テストを一緒に実行して落ちる、になります)",
		pkgPath, strings.Join(tests, "、"))
}

// coverRetryWarning は、テスト元 pkgPath のテスト test が、カバレッジの測定では単独で失敗したが、測定のあとで単独に
// もう一度だけ実行すると通ったので(coverage.Map.Retried)、単独で失敗するテストとみなさないときの
// 知らせです。並列の測定の負荷で揺れたテストの代わりですが、
// 単独でときどき落ちるテストなら、変異と関係なく Killed になることがあるので、名前を出します(recheckWarning と同じ)。
// 測定の時点で作るので、判定にどう使ったか(1 本ずつか、ほかの理由で一緒にか、テスト元を外したか)には触れません
// (ほかの警告と食い違わないため)。実行のたびに変わるもの(出力や時間)は入れません(キャッシュに残し、1 段目で
// 出し直すため)。
func coverRetryWarning(pkgPath, test string) string {
	return fmt.Sprintf("%s のテスト %s は、カバレッジの測定では単独で実行すると失敗しましたが、測定のあとで単独にもう一度実行すると通ったので、単独で失敗するテストとはみなしません(単独でときどき落ちるテストなら、変異と関係なく Killed になることがあります)",
		pkgPath, test)
}

// aloneFailureWarning は、テスト元 pkgPath のテスト test が、感染の記録でも、変異なしの単独の確かめでも落ちた
// ときの警告です(カバレッジの測定では単独で通ったが、単独では不安定なテスト)。そのテストを使うミュータントは、
// テスト元の全テストを 1 つのプロセスで一緒に実行して判定します。noInf
// (--no-infection)では記録しないので、単独の確かめだけに触れます。テストごとに 1 つにするのは、パッケージの束を
// またいで同じテストの警告を 1 回にするためです。
func aloneFailureWarning(pkgPath, test string, noInf bool) string {
	how := "感染の記録でも、変異なしの単独の実行でも"
	if noInf {
		how = "変異なしの単独の実行で"
	}
	return fmt.Sprintf("%s のテスト %s は、%s失敗しました。このテストを使うミュータントは、このパッケージの全テストを 1 つのプロセスで一緒に実行して判定します(Killed の意味が、全テストを一緒に実行して落ちる、になります)",
		pkgPath, test, how)
}

// recheckWarning は、テスト元 pkgPath のテスト test が、感染の記録のモードでは落ちたが、変異なしの単独の確かめでは
// 通ったので、1 本ずつ単独で実行して判定に使ったときの知らせです(記録のモードでだけ落ちるテストなら問題ないが、
// 単独でときどき落ちるテストなら、変異と関係なく Killed になりうるので、名前を出す)。
func recheckWarning(pkgPath, test string) string {
	return fmt.Sprintf("%s のテスト %s は、感染の記録のモードでは失敗しましたが、変異なしの単独の実行では通ったので、1 本ずつ単独で実行して判定に使いました(単独でときどき落ちるテストなら、変異と関係なく Killed になることがあります)",
		pkgPath, test)
}

// baselineFailureWarning は、テスト元 pkgPath の変異なしの全テストが失敗したので、ほかのパッケージの判定に
// 使わないときの警告です。failed は最初に失敗したトップレベルのテストの名前で、わからなければ空です。
// 実行のたびに変わるもの(出力や時間)は入れません(キャッシュに残し、同じ警告を 1 回だけにするため)。
func baselineFailureWarning(pkgPath, failed string) string {
	detail := ""
	if failed != "" {
		detail = "(最初に失敗したテスト: " + failed + ")"
	}
	return fmt.Sprintf("%s のテストは、変異なしで実行すると失敗しました%s。落ちるテストの組を使う、ほかのパッケージのミュータントの判定には、このパッケージのテストを使いません",
		pkgPath, detail)
}

// coverFailureWarning は、テスト元 pkgPath のカバレッジ用のビルドか、テストの一覧の取得(stage)が失敗したので、
// ほかのパッケージの判定に使わないときの警告です。実行のたびに変わるもの(go の出力)は入れません
// (baselineFailureWarning と同じ理由)。
func coverFailureWarning(pkgPath, stage string) string {
	return fmt.Sprintf("%s のテストのカバレッジを測れませんでした(%sが失敗しました)。ほかのパッケージのミュータントの判定には、このパッケージのテストを使いません",
		pkgPath, stage)
}

// warn は警告を足します。同じ警告は 1 回だけにします(--cross-package では、1 つのテスト元の警告が、
// それがリンクするパッケージごとに出るため)。
func (r *Report) warn(warnings ...string) {
	for _, w := range warnings {
		if !slices.Contains(r.Warnings, w) {
			r.Warnings = append(r.Warnings, w)
		}
	}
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
// 同時に動かす数を増やしても、CPU が詰まると速くならず、1 本が遅くなるだけです。
func DefaultParallel(numCPU int) int {
	return max(1, min(numCPU/2, MaxDefaultParallel))
}

// Run は対象パッケージの全ミュータントを埋め込み、テストを使うパッケージ(テスト元)ごとにテストバイナリを
// 1 回だけビルドして、ミュータントごとに実行します。ミュータントは、そのパッケージのテストで判定します。
// cfg.CrossPackage なら、そのパッケージをリンクする、今回の対象のテスト元すべてのテストで判定します。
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
	tc = withProgress(tc, cfg.Progress)
	var envJob *job[map[string]string]
	var depJob *job[depSums]
	// dry-run は、キャッシュもテスト元も使わないので、go env も、依存のハッシュのための go list も起こさない(読み込みの
	// tc.load は起こす)。
	if cfg.CacheDir != "" && !cfg.DryRun {
		envJob = start(ctx, func(ctx context.Context) (map[string]string, error) { return tc.goEnv(ctx, dir) })
		defer envJob.stop()
	}
	// go list は、キャッシュを使わなくても起こす(テスト元を、ビルド制約で外れるテストファイルを数えずに決めるため。
	// hasTests。--cross-package は、ほかのパッケージのテストも調べる)。
	if !cfg.DryRun {
		depJob = start(ctx, func(ctx context.Context) (depSums, error) { return depHashes(ctx, tc, dir, patterns) })
		defer depJob.stop()
	}
	pkgs, err := tc.load(dir, patterns)
	if err != nil {
		return nil, err
	}

	var use []string // nil ならすべて
	if cfg.Mutators != nil {
		if use, err = mutators.Select(cfg.Mutators); err != nil {
			return nil, err
		}
		if len(use) == len(mutators.All) {
			use = nil
		}
	}
	opts := instrument.Options{Mutators: use}
	excluder, err := newFileExcluder(dir, cfg.ExcludeFiles)
	if err != nil {
		return nil, err
	}
	if excluder != nil {
		opts.SkipFile = excluder.match
	}
	var calls *mutators.CallMatcher
	if len(cfg.SkipCalls) > 0 {
		if calls, err = mutators.NewCallMatcher(cfg.SkipCalls); err != nil {
			return nil, fmt.Errorf("--skip-calls: %w", err)
		}
		opts.SkipCall = calls.Match
	}
	in, err := instrument.New(pkgs, opts)
	if err != nil {
		return nil, err
	}
	// 注釈の書き方の誤りと、当たらない除外のパターン。毎回ソースから決め直すので、キャッシュ(pkgWarnings)には残さない。
	notices := append(noticeWarnings(dir, in.Notices), excluder.unused()...)
	if use == nil || slices.Contains(use, mutators.StmtName) {
		// 呼び出しのパターンは、STMT の場所を調べるときにだけ照らすので、STMT を作らない回は知らせない。
		notices = append(notices, calls.Unused()...)
	}
	// --since の変更範囲は 1 回だけ求め、止めたものと判定するものを同じ範囲で選ぶ。
	changes, err := sinceChanges(ctx, dir, cfg.Since)
	if err != nil {
		return nil, err
	}
	if cfg.DryRun {
		return dryRun(cfg, in, changes, notices), nil
	}
	ignored := sinceSelect(changes, ignoredMutants(in.Ignored))
	tmp, err := os.MkdirTemp("", "gomutator-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	// TMP(TMPDIR)が相対パスだと、MkdirTemp も相対パスを返す。テストバイナリはパッケージのディレクトリで動くので、
	// 記録のファイル(GOMUTATOR_RECORD)などのパスがずれないよう、絶対パスにする。
	if tmp, err = filepath.Abs(tmp); err != nil {
		return nil, err
	}
	b := &builder{dir: dir, tmp: tmp, in: in, excluded: map[int]string{}, tc: tc}
	if err := b.regenerate(); err != nil {
		return nil, err
	}

	rep := &Report{Total: len(in.Mutants) + len(in.Ignored), Since: cfg.Since}
	rep.ExcludedFiles, rep.ExcludedMutants = excludedCounts(changes, in.Excluded)
	rep.warn(notices...)

	// go list の結果は、テスト元を決めるのに使う(ビルド制約で外れるテストファイルを数えない。hasTests)。--cross-package
	// でなければ、読めなくても止めず、ディレクトリの *_test.go で見る(キャッシュを使うなら、そちらで同じエラーを返す)。
	var deps depSums
	if depJob != nil {
		d, err := depJob.wait()
		switch {
		case err == nil:
			deps = d
		case cfg.CrossPackage:
			return nil, err
		}
	}
	sources := sourcesFor(pkgs, deps, cfg.CrossPackage)
	// テストファイルがビルド制約ですべて外れるパッケージ。タグの付け忘れに気づけるよう、毎回出す(キャッシュに残さない)。
	// --since では、変更と交差するミュータントのあるパッケージだけ。
	rep.warn(constrainedWarnings(pkgs, deps, sinceSelect(changes, in.Mutants))...)
	sources.all = !cfg.CrossUncovered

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
			goEnv, err := envJob.wait()
			if err != nil {
				return nil, err
			}
			goWork := goEnv["GOWORK"]
			if goWork == "off" {
				goWork = ""
			}
			// ワークスペースでは、読み込んだパッケージの go.mod はパターンで変わるので、キーに入れない。
			// go.mod が効くもの(言語の版と選ばれる版)は、fingerprints がパッケージごとに入れる。
			var goMods []string
			for _, p := range pkgs {
				if p.GoMod != "" && goWork == "" {
					goMods = append(goMods, p.GoMod)
				}
			}
			deps, err := depJob.wait()
			if err != nil {
				return nil, err
			}
			env, err := cache.EnvKey(goEnv, goMods, goWork, cfg.ToolVersion, tool)
			if err != nil {
				return nil, err
			}
			// NoReuse のときも読んでおく。判定には使わないが、今回対象にしないパッケージの記録を
			// 保存のときに消さないため。
			snap = cache.Load(filepath.Join(cfg.CacheDir, cache.FileName), env)
			if fps, testHashes, err = fingerprints(deps, pkgs, env, sources); err != nil {
				return nil, err
			}
		}
	}

	// --since: 変更範囲と交差するミュータントだけを判定する。
	selected := sinceSelect(changes, in.Mutants)
	byPkg := map[string][]instrument.Mutant{}
	for _, m := range selected {
		byPkg[m.PkgPath] = append(byPkg[m.PkgPath], m)
	}
	cfg.Progress.begin(len(byPkg))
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
	// 注釈で止めたミュータントは、作らなかったのと同じく判定していないので、--mutators の一部と同じく併合する
	// (注釈はコメントなのでハッシュを変えない。外したときに前の記録を 1 段目で使い回せる)。
	for pkg := range in.Filtered {
		if len(byPkg[pkg]) > 0 {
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
	env := &runEnv{cfg: cfg, dir: dir, tmp: tmp, rep: rep, b: b, tc: tc, patterns: patterns}
	pkgWarnings := map[string][]string{}
	unstamped := map[string]bool{} // 変異なしで落ちたか、カバレッジを測れなかったテスト元を外したパッケージ(saveSnapshot)
	for _, p := range pkgs {
		mutants := byPkg[p.PkgPath]
		if len(mutants) == 0 {
			continue
		}
		cfg.Progress.startPackage(p.PkgPath, len(mutants)) // 表示だけ(判定に効かない)
		var prev *cache.Package
		if snap != nil {
			if !cfg.NoReuse {
				prev = snap.Packages[p.PkgPath]
			}
		}

		// 1 段目: 判定するミュータントがすべて、今回と同じパッケージのハッシュで判定済みなら、
		// 何も実行せずに全部使い回す。--since で一部だけを判定したあとでも使える。
		if prev != nil {
			if results, ok := reuseAll(mutants, prev, b.excluded, fps[p.PkgPath], cfg.Timeout, cfg.NoInfection); ok {
				rep.Results = append(rep.Results, results...)
				rep.warn(prev.Warnings...)
				pkgWarnings[p.PkgPath] = prev.Warnings
				continue
			}
		}

		linking := sources.linking(p.PkgPath)
		pr := pkgRun{env: env, p: p, sources: linking, mutants: mutants, prev: prev, testHashes: testHashesFor(testHashes, p.PkgPath, linking)}
		results, warnings, err := pr.run(ctx)
		if err != nil {
			return nil, err
		}
		rep.Results = append(rep.Results, results...)
		rep.warn(warnings...)
		pkgWarnings[p.PkgPath] = warnings
		unstamped[p.PkgPath] = pr.dropped
	}
	// map の range の包みを外したこと(build と unwrapMapRanges)。キャッシュには残さない(使い回す回はビルドしない)。
	rep.warn(b.mapWarnings...)
	// 外した変異の場所のミュータントは、実行したかどうかによらず CompileError にする。
	// (テストのないパッケージの場所が、それを import するパッケージのビルドで外れることがある)
	for i := range rep.Results {
		if reason, ok := b.excluded[rep.Results[i].Site]; ok {
			r := &rep.Results[i]
			r.Status, r.Reason, r.Tests, r.AllTests, r.Reused, r.KilledBy = CompileError, reason, nil, false, false, ""
			r.Narrowed, r.Uninfected = false, false
		}
	}
	// 取り消されたのに途中のどこもエラーを返さなかったときも、判定しきっていない結果を保存しない。
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if snap != nil {
		saveSnapshot(snap, rep.Results, pkgWarnings, fps, partial, unstamped)
		if err := snap.Save(filepath.Join(cfg.CacheDir, cache.FileName)); err != nil {
			return nil, fmt.Errorf("キャッシュを保存できませんでした: %w", err)
		}
	}
	// 注釈で止めたミュータントと --skip-calls で外した文。判定せず、キャッシュにも残さない(保存のあとで足す)。
	rep.Results = append(rep.Results, ignoredResults(ignored, in.Ignored)...)
	if cfg.NoInfection {
		// 感染で選ばない回は記録しないので、使い回した判定(速いテストだけで決めて、どのテストも実行した Survived)にも、
		// 記録の印 Uninfected を出さない。キャッシュには残し、既定の回で
		// 使い回すときに戻す。
		for i := range rep.Results {
			rep.Results[i].Uninfected = false
		}
	}
	rep.Builds = b.builds
	for _, r := range rep.Results {
		if r.Reused {
			rep.Reused++
		}
	}
	sortResults(rep.Results)
	return rep, nil
}

// sortResults は、結果をファイルの名前の順に、同じファイルではミュータントの ID の順(ソースの順)に並べます。
func sortResults(results []MutantResult) {
	sort.SliceStable(results, func(i, j int) bool {
		a, b := results[i], results[j]
		if a.Pos.Filename != b.Pos.Filename {
			return a.Pos.Filename < b.Pos.Filename
		}
		return a.ID < b.ID
	})
}

// diffChanged は diff.Changed です(テストで、呼んだ回数を数えるために差し替える)。
var diffChanged = diff.Changed

// sinceChanges は、since が空でなければ、その ref からの変更範囲(internal/diff)を返します。空なら nil です。
// 1 回の実行で 1 回だけ求め、止めたミュータントと判定するミュータントの両方を、同じ範囲で選びます。
func sinceChanges(ctx context.Context, dir, since string) (*diff.Changes, error) {
	if since == "" {
		return nil, nil
	}
	return diffChanged(ctx, dir, since)
}

// sinceSelect は、changes が nil でなければ、それと交差するミュータントだけを返します。nil なら mutants をそのまま
// 返します。
func sinceSelect(changes *diff.Changes, mutants []instrument.Mutant) []instrument.Mutant {
	if changes == nil {
		return mutants
	}
	var selected []instrument.Mutant
	for _, m := range mutants {
		if changes.Intersects(m.File, m.StartLine, m.EndLine) {
			selected = append(selected, m)
		}
	}
	return selected
}

// dryRun は、Config.DryRun の実行です。ミュータントを --since で選び、判定せずに Pending として返します。
// 埋め込んだファイルも書き出さず、キャッシュも読み書きしません。
func dryRun(cfg Config, in *instrument.Instrumenter, changes *diff.Changes, notices []string) *Report {
	selected := sinceSelect(changes, in.Mutants)
	ignored := sinceSelect(changes, ignoredMutants(in.Ignored))
	rep := &Report{Total: len(in.Mutants) + len(in.Ignored), Since: cfg.Since, DryRun: true}
	rep.ExcludedFiles, rep.ExcludedMutants = excludedCounts(changes, in.Excluded)
	rep.warn(notices...)
	for _, m := range selected {
		rep.Results = append(rep.Results, MutantResult{Mutant: m, Status: Pending})
	}
	rep.Results = append(rep.Results, ignoredResults(ignored, in.Ignored)...)
	sortResults(rep.Results)
	return rep
}

// excludedCounts は、--exclude-files で外したミュータント excluded のうち、changes と交差するもの(changes が nil なら
// すべて)の、ファイルの数とミュータントの数です。
func excludedCounts(changes *diff.Changes, excluded []instrument.Mutant) (files, mutants int) {
	seen := map[string]bool{}
	for _, m := range sinceSelect(changes, excluded) {
		if !seen[m.File] {
			seen[m.File] = true
			files++
		}
		mutants++
	}
	return files, mutants
}

// ignoredMutants は、注釈で止めたミュータントと --skip-calls で外した文の、Mutant だけを返します(--since で選ぶため)。
func ignoredMutants(ignored []instrument.IgnoredMutant) []instrument.Mutant {
	out := make([]instrument.Mutant, len(ignored))
	for i, m := range ignored {
		out[i] = m.Mutant
	}
	return out
}

// ignoredResults は、注釈で止めたミュータントと --skip-calls で外した文のうち selected(--since で選んだもの)を、
// Ignored の結果にします。Reason は注釈に書いた理由、SkippedCall は外した呼び出しの呼び出し先です。
func ignoredResults(selected []instrument.Mutant, all []instrument.IgnoredMutant) []MutantResult {
	byID := map[int]instrument.IgnoredMutant{}
	for _, m := range all {
		byID[m.ID] = m
	}
	out := make([]MutantResult, len(selected))
	for i, m := range selected {
		out[i] = MutantResult{Mutant: m, Status: Ignored, Reason: byID[m.ID].Reason, SkippedCall: byID[m.ID].Call}
	}
	return out
}

// noticeWarnings は、注釈の知らせ(instrument.Notice)を、dir からの相対パスと行を頭に付けた警告の文にします。
func noticeWarnings(dir string, notices []instrument.Notice) []string {
	out := make([]string, len(notices))
	for i, n := range notices {
		name := n.Pos.Filename
		if rel, err := filepath.Rel(dir, name); err == nil {
			name = rel
		}
		out[i] = fmt.Sprintf("%s:%d: %s", filepath.ToSlash(name), n.Pos.Line, n.Msg)
	}
	return out
}

// hasTests は、パッケージ p に、今のビルドの設定(GOFLAGS の -tags、GOOS など)で使うテストファイルがあるかを返します。
// go list の結果(deps.local)にあればそれで、なければディレクトリの *_test.go で見ます(hasTestFiles)。テストファイルが
// ビルド制約ですべて外れるパッケージ(//go:build integration のテストしかないなど)をテスト元にすると、go test -c が
// テストバイナリを作らず、実行全体がエラーで止まるためです。
func hasTests(p *instrument.Package, deps depSums) bool {
	if lp, ok := deps.local[p.PkgPath]; ok {
		return len(lp.TestGoFiles)+len(lp.XTestGoFiles) > 0
	}
	return hasTestFiles(p.Dir)
}

// constrainedWarnings は、ミュータントのあるパッケージのうち、ディレクトリに *_test.go はあるが、今のビルドの設定
// (GOFLAGS の -tags、GOOS など)ではすべて外れる(go list がテストファイルを返さない)ものの
// 警告です。そのパッケージはテストのないパッケージとして判定するので、タグを付け忘れると、テストのないコードに見えます。
func constrainedWarnings(pkgs []*instrument.Package, deps depSums, mutants []instrument.Mutant) []string {
	withMutants := map[string]bool{}
	for _, m := range mutants {
		withMutants[m.PkgPath] = true
	}
	var out []string
	for _, p := range pkgs {
		lp, ok := deps.local[p.PkgPath]
		if !ok || !withMutants[p.PkgPath] || len(lp.TestGoFiles)+len(lp.XTestGoFiles) > 0 || !hasTestFiles(p.Dir) {
			continue
		}
		out = append(out, fmt.Sprintf("%s のテストファイルは、今のビルドの設定(GOFLAGS の -tags、GOOS など)ですべて外れるので、テストのないパッケージとして判定します(タグの付いたテストを使うなら、GOFLAGS=-tags=… を付けて実行してください)", p.PkgPath))
	}
	return out
}

// hasTestFiles は、ディレクトリ dir にテストファイルがあるかを返します(ビルド制約は見ない)。go がビルドの設定と関係なく
// いつも無視する、_ と . で始まる名前のファイルは数えません。
func hasTestFiles(dir string) bool {
	m, _ := filepath.Glob(filepath.Join(dir, "*_test.go"))
	return slices.ContainsFunc(m, func(p string) bool {
		name := filepath.Base(p)
		return !strings.HasPrefix(name, "_") && !strings.HasPrefix(name, ".")
	})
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
// かかった時間を返します。args はテストバイナリに渡す引数です(空なら全テスト)。
func Baseline(ctx context.Context, bin, pkgDir string, args ...string) (time.Duration, error) {
	start := time.Now()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = pkgDir
	cmd.Env = environ(-1)
	out, err := proctree.CombinedOutput(cmd)
	if err != nil {
		return 0, fmt.Errorf("%w: %w\n%s", errBaselineFailed, err, out)
	}
	return time.Since(start), nil
}

// maxRunPattern は -test.run に渡す正規表現の長さの上限です。Windows のコマンドラインは
// 32767 文字までなので、余裕をみて、これを超えるときは全テストを実行します。
const maxRunPattern = 16 << 10

// maxCoverPkg は -coverpkg に渡す値の長さの上限です(maxRunPattern と同じ理由)。
const maxCoverPkg = 16 << 10

// coverPkgs は、テスト元のカバレッジ用のビルドで -coverpkg に渡すものを返します。ふつうはリンク先 links
// (読み込んだパッケージのインポートパス)です。カンマでつなぐと limit を超えるときは、読み込みに使った
// パターン patterns を渡します。リンク先はどれも読み込んだパッケージで、読み込んだパッケージはどれも patterns に
// 一致するので、計測するパッケージはリンク先を含みます(go は -coverpkg のパターンを、go test を実行する
// ディレクトリから解釈する)。多く計測した分のブロックは、どのミュータントとも照合しないので、判定は変わりません
// (ミュータントの位置を引くのは、そのパッケージをリンクするテスト元のマップだけ)。
func coverPkgs(links, patterns []string, limit int) []string {
	if len(strings.Join(links, ",")) <= limit {
		return links
	}
	return patterns
}

// selectTests は、ミュータント m を判定するために、テスト元 sources(カバレッジを測ったもの)のどのテストを
// 実行するかを決めます。
//
//   - どのテスト元のマップにも m の位置を含むブロックがなければ、全テスト元の全テストを実行します
//     (パッケージ変数の初期化式など、どのテストが通るかわからない)。
//   - 単独で失敗するテストのあるテスト元は、カバレッジを信用できないので、NoCoverage にもせず、全テストを実行します。
//   - それ以外のテスト元は、m の位置を通るテストだけを実行します。
//   - 実行するテストが 1 つもなければ NoCoverage です(テストのないテスト元も同じ)。
func selectTests(m instrument.Mutant, sources []*testSource) MutantResult {
	covered := make([][]string, len(sources))
	known := false
	for i, s := range sources {
		var k bool
		covered[i], k = s.cov.TestsFor(m.PkgPath, m.File, m.Pos.Line, m.Pos.Column)
		known = known || k
	}
	var units []runUnit
	for i, s := range sources {
		u := runUnit{src: s, tests: covered[i]}
		if !known || len(s.cov.Failed) > 0 {
			u.tests, u.all = s.cov.Tests, true
		}
		if len(u.tests) > 0 {
			units = append(units, u)
		}
	}
	r := MutantResult{Mutant: m}
	r.useUnits(units)
	return r
}

// runMutants は、results のうち添字が toRun にあるものを、テスト元 s のバイナリで並べて実行し、Status と KilledBy を
// 埋め、ミュータントを有効にしてテストバイナリを起動した回数を返します。results[i] の s での単位(selectTests で
// 決め、plan で実行するテストを決める)は前もって決めておきます。own は s が判定するミュータントのパッケージ自身の
// テスト元であること、timeout は --timeout(0 なら起動ごとの既定の上限)です。
//
// ふつうの単位は、pick のテストを 1 本ずつ単独で(-test.run=^(TestX)$)、pick の順(測った時間の短い順)に実行し、
// 最初に落ちたか時間切れになったところで止めます。起動の既定の
// 上限は、そのテストの時間から決めます(testLimit)。together の単位は、テスト元の全テストを 1 つのプロセスで
// -test.failfast で一緒に実行します(テストを単独で実行する前と同じ実行。上限は togetherLimit)。通り抜けたもの(Survived)は Status を
// Survived にし、KilledBy は空のままです。時間切れになったら、その起動の上限と既定の上限を limit と defaultLimit に
// 入れます(キャッシュの Entry.Limit と DefaultLimit)。
//
// pg には、組の数と、ミュータントを 1 つ終えるたびに書きます(表示だけ。nil なら書かない)。
func runMutants(ctx context.Context, tc toolchain, s *testSource, results []MutantResult, toRun []int, parallel int, own bool, timeout time.Duration, pg *Progress) (int, error) {
	pg.batchStart(len(toRun))
	errs := make([]error, len(toRun))
	var launches atomic.Int64
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	type launch struct {
		args []string
		def  time.Duration // 既定の上限
	}
	for j, i := range toRun {
		r := &results[i]
		u := r.unit(s)
		var runs []launch
		if u.together {
			// 全テストを一緒に実行する(全テストの変異なしの実行で裏付ける)。
			runs = append(runs, launch{[]string{"-test.failfast"}, togetherLimit(s, own, parallel)})
		} else {
			for _, t := range u.pick {
				runs = append(runs, launch{[]string{"-test.run=" + coverage.RunPattern([]string{t})}, testLimit(s, t, own)})
			}
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			defer pg.mutantDone()
			r.Status, r.KilledBy = Survived, ""
			for k, l := range runs {
				launches.Add(1)
				limit := cmp.Or(timeout, l.def)
				st, name, err := tc.runMutant(ctx, s.bin, s.dir, r.Mutant, l.args, limit)
				if err != nil {
					errs[j] = err
					return
				}
				if st == Survived {
					continue
				}
				r.Status = st
				if st == Timeout {
					r.limit, r.defaultLimit = limit, l.def
				}
				if st == Killed && !u.together {
					// 単独の実行なので、落ちたのはこのテスト(出力の「--- FAIL:」は、テストが起動した子プロセスの
					// 出力が混ざると別の名前になりうるので使わない)。
					name = u.pick[k]
				}
				if name != "" {
					r.KilledBy = s.testName(r.PkgPath, name)
				}
				return
			}
		}()
	}
	wg.Wait()
	return int(launches.Load()), errors.Join(errs...)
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

// environ は親の環境変数から GOMUTATOR_ACTIVE と GOMUTATOR_RECORD(記録のモード)と GOMUTATOR_MAPORDER(記録の
// map の順)を除き、id が 0 以上ならその ID を設定して返します。gomutator を自分に当てたとき、runner のテストの中の
// gomutator が起動するテストバイナリが、外側の記録のファイルに違う ID を書かず、外側の順を継がないように、記録の
// 変数も除きます。
// Windows では環境変数の名前の大文字と小文字を区別しないので、比べるときも区別しません。
func environ(id int) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(name, instrument.EnvActive) || strings.EqualFold(name, instrument.EnvRecord) ||
			strings.EqualFold(name, instrument.EnvMapOrder) {
			continue
		}
		env = append(env, kv)
	}
	if id >= 0 {
		env = append(env, instrument.EnvActive+"="+strconv.Itoa(id))
	}
	return env
}
