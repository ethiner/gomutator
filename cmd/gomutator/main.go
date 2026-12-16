// Command gomutator is a diff-driven mutation testing tool for Go.
//
// It is still a prototype. The kinds of mutations it supports are listed in doc.go of
// internal/mutators.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ethiner/gomutator/internal/mutators"
	"github.com/ethiner/gomutator/internal/report"
	"github.com/ethiner/gomutator/internal/runner"
)

// version is meant to be overridden with -ldflags at release time.
var version = "0.0.0-dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, runner.Run))
}

// mutationRunner is a function that runs mutation testing. The real one is runner.Run.
type mutationRunner func(context.Context, runner.Config) (*runner.Report, error)

// run interprets the arguments and returns the exit code. It is separate from main so that tests
// can call it. The run subcommand is delegated to runMutation, which tests replace to avoid real,
// heavy runs.
func run(args []string, stdout, stderr io.Writer, runMutation mutationRunner) int {
	if len(args) == 0 {
		usage(stderr)
		return 1
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(stdout, version)
		return 0
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	case "run":
		return runCmd(args[1:], stdout, stderr, runMutation)
	default:
		fmt.Fprintf(stderr, "不明なサブコマンドです: %s\n\n", args[0])
		usage(stderr)
		return 1
	}
}

func usage(w io.Writer) {
	fmt.Fprintf(w, `使い方: gomutator <サブコマンド> [引数]

サブコマンド:
  run [フラグ] [パッケージ...]   ミューテーションテストを実行する(省略時は ./...)
  version                       バージョンを表示する
  help                          この説明を表示する

run のフラグ:
  --no-cache           前回の結果(.gomutator/)を使わずに全部やり直す。今回の結果は保存し直す
  --cross-package      各ミュータントを、自分のパッケージのテストに加えて、指定したパッケージのうちそれをリンクする
                       ほかのパッケージのテスト(e2e のようなテストファイルだけのパッケージを含む)でも判定する
                       (全部の範囲。--cross-package=all と書いても同じ)。自分のテストで生き残ったミュータントも、
                       ほかのパッケージのテストで実行する。gomutator 自身では、付けないときの約 2 倍の時間で、
                       NoCoverage が 294 個から 205 個に減る
  --cross-package=uncovered
                       ほかのパッケージのテストで判定するのを、自分のパッケージのテストが通らないミュータント
                       (付けなければ NoCoverage になるもの)だけにする(速い範囲)。--since で、ほかのパッケージの
                       カバレッジの測定を省けることがある。gomutator 自身では、付けないときの約 1.1 倍の時間で、
                       全部の範囲より 46 個少なく検出
  --no-infection       感染で選ばずに、通るテストをすべて 1 本ずつ単独で実行する(比べるときと、問題を切り分ける
                       とき用)。既定では、通るテストを 1 つずつ記録のモードで実行して、変異の場所で値が元と変わる
                       (感染する)テストと速いテストだけを 1 本ずつ単独で実行し、どのテストも感染しないものは
                       速いテストが通れば Survived にする(記録では値が変わらない、と出す)。どちらも Killed は「通るテストのどれかを
                       単独で実行すると落ちる」(単独で失敗するテストがあるパッケージは、全テストを一緒に実行する。
                       カバレッジの測定で落ちたテストは、単独でもう一度実行して通れば、単独で失敗するとみなさない)。
                       前回に感染で選んで出した判定は、付けた回では使い回さずにやり直す(付けた回の Survived は、
                       付けない回でやり直す)。付けた回は「記録では値が変わらない」を出さない
  --since <ref>        ref と HEAD の共通の祖先から作業ツリーまでの変更(コミットしていない変更と
                       未追跡のファイルを含む)と交差するミュータントだけを判定する
  --mutators <名前,…>  使う mutator をカンマ区切りで選ぶ(省略時はすべて)。大文字と小文字は区別しない
                       ROR(比較演算子。ポインターやインターフェースなどの == と != は入れ替えだけ)、
                       AOR(算術演算子と代入演算子)、COND(if と for の条件)、STMT(文の削除)、
                       ZERO(戻り値のゼロ値)
  --format <形式>      結果の形式(省略時は text)
                       text   1 行に 1 ミュータントずつと、最後にスコア
                       json   mutation-testing-elements の JSON(HTML のビューアで読める)
                       github GitHub Actions のアノテーション(検出できなかったミュータントに警告を付ける)
  --output <パス>      結果を標準出力ではなくファイルに UTF-8 で書く(PowerShell 5.1 の > は UTF-16 になるため)
  --min-score <数>     スコア(0 から 100)がこの値を下回ったら、結果を書いたあとに終了コード 1 で終わる
                       (省略時は 0。このときはスコアによらず終了コード 0 で終わる)。--since や --mutators を付けたときは、
                       その回に判定したミュータントのスコアで比べる。判定するミュータントがなければ比べない
  --timeout <時間>     テストバイナリの起動 1 回の上限(30s、2m など)。これを超えたら Timeout(検出した側)にする。
                       テストを 1 本ずつ起動するので、ミュータント 1 個では、実行するテストの本数だけ待つことがある
                       (省略時は起動ごとに決める。テスト 1 本の起動は、そのテストをカバレッジの測定で測った時間と、
                       計装の入ったバイナリで変異なしにそのテストだけを実行した時間(自分のパッケージのテストでは、
                       変異なしの全テストの時間 T まで)の、長いほうの 3 倍に 5 秒を足した値。
                       全テストを一緒に実行する起動は、変異なしで全テストを 1 本だけ実行した時間 T と、
                       測定で測った全テストの時間の合計 S と、並列の数 P から、3 × min(P × T, max(T, S)) + 5 秒。
                       --cross-package のほかのパッケージのテストでは 3 × max(S, T) + 5 秒)。
                       前回 Timeout だったものは、今回の上限のほうが長ければ、前回の結果を使わずにやり直す
  --parallel <数>      同時に実行するテストバイナリの数。ミュータントの実行とカバレッジの測定の両方に効く
                       (省略時は CPU の数の半分で、%d まで。この機械では %d)。パッケージは 1 つずつ順に処理する。
                       多くすると、テストが遅くなって上限を超え、終わるはずのミュータントが Timeout になることがある
  --dry-run            判定せずに、判定するミュータントの一覧と、mutator ごととパッケージごとの数だけを出す
                       (ビルドもテストもせず、前回の結果も読み書きしない)。--since などの絞り込みはそのまま効く。
                       --format は text と json だけ(json の状態は Pending)
  --no-progress        進み具合を標準エラーに出さない。出すときは、標準エラーが端末なら 1 行を毎秒書き直し、
                       端末でなければ(CI のログなど。環境変数 CI があるときと TERM=dumb も)、初めの 30 秒は
                       何も出さず、そのあとは作業をするパッケージの始まりと 30 秒ごとに「gomutator 進み具合: 」で
                       始まる 1 行を出す
  --exclude-files <パターン,…>
                       合うファイルにミュータントを作らない(結果には出さず、外した数を text と github の最後に
                       1 行で出す)。何度でも書ける。/ を含まない
                       パターンはファイル名(*_gen.go)、含むパターンはカレントディレクトリからの相対パス
                       (internal/legacy/、cmd/**/main.go)で比べる。** は 0 個以上のディレクトリ、/ で終わると
                       その下のすべて。どのファイルにも当たらないパターンは警告を出す
  --skip-calls <パターン,…>
                       呼ぶだけの文を STMT で判定しない関数(外した文は Ignored として出す)。何度でも書ける。
                       受け手と引数の式に関数の呼び出し(型の変換と len などを除く)やチャネルの受信や関数
                       リテラルがある文は、合っても判定する。パッケージパス
                       (log/slog)か「パッケージパス.名前」(log.Print*、log.Logger.Print*。メソッドは 型.名前)で
                       書き、名前には * などを使える(* は . を越えない)。どの文にも合わないパターンは警告を
                       出す。default は既定のリスト、none は何も外さない。標準出力への表示も外すときは
                       default,fmt.Print* と書く。省略時は default:
%s

変異を止めるソースの注釈(止めたミュータントは判定せず、Ignored として理由と一緒に出す。スコアには入れない):
  //gomutator:ignore <mutator,…|all> <理由>
                       行の末尾に書くとその行(とその行で始まるか終わる文の STMT)、関数(トップレベルの宣言)の
                       doc コメントに書くとその全体、独立した行に書くと次の行(とその行で始まる文の全体)の
                       ミュータントを止める。文は複数行の全体で、if や for や case は本体の前まで、関数リテラル
                       の本体は除く。
                       mutator は ROR,STMT のようにカンマで区切る。ROR:<= や COND:true のように、置換(結果の
                       → の右側)を 1 つに絞れる。AOR:-→+ のように元も選べる(ROR と AOR。ROR:==→* は元が
                       == のもののすべての置換)
  //gomutator:file-ignore <mutator,…|all> <理由>
                       ファイルの全体のミュータントを止める
`, runner.MaxDefaultParallel, runner.DefaultParallel(runtime.NumCPU()), wrapList(mutators.DefaultSkipCalls, 23, 72))
}

// wrapList joins items with commas and wraps them so that no line exceeds width characters. Each
// line is indented by indent spaces (no newline is added after the last line).
func wrapList(items []string, indent, width int) string {
	pad := strings.Repeat(" ", indent)
	var lines []string
	line := ""
	for i, item := range items {
		if i < len(items)-1 {
			item += ","
		}
		if line != "" && indent+len(line)+len(item) > width {
			lines = append(lines, pad+line)
			line = ""
		}
		line += item
	}
	return strings.Join(append(lines, pad+line), "\n")
}

// formats are the formats accepted by --format.
var formats = []string{"text", "json", "github"}

// runOptions holds the arguments of the run subcommand.
type runOptions struct {
	patterns  []string
	noCache   bool
	cross     bool // --cross-package
	uncovered bool // --cross-package=uncovered (fast mode)
	noInf     bool // --no-infection
	since     string
	mutators  []string      // nil means all
	format    string        // one of formats
	output    string        // empty means stdout
	minScore  float64       // 0 to 100; exit with code 1 if the score is below this (never with 0)
	timeout   time.Duration // limit for one launch of a test binary; 0 means it is decided per launch from the times of the tests it runs
	parallel  int           // number of test binaries to run at once; 0 means runner.DefaultParallel
	dryRun    bool          // only list the mutants without evaluating them
	noProg    bool          // --no-progress (print no progress)
	// excludeFiles holds the --exclude-files patterns (split at commas, in the order written).
	excludeFiles []string
	// skipCalls is --skip-calls expanded by mutators.ExpandSkipCalls. If the flag is omitted, it is
	// the default list.
	skipCalls []string
}

// parseRunArgs parses the arguments of run. It does not use the flag package, so that the error
// messages are worded by gomutator itself. Flags can be written as either -name or --name, and
// values as either "--since ref" or "--since=ref".
func parseRunArgs(args []string) (runOptions, error) {
	o := runOptions{format: "text"}
	var skipCalls []string // --skip-calls values before expansion; nil if omitted
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			o.patterns = append(o.patterns, a)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		// takeValue reads the value of a flag. For "--name value" it consumes the next argument. An
		// empty value and a value starting with - (the next flag mistaken for a value) are errors.
		takeValue := func(example string) error {
			if !hasValue {
				if i+1 >= len(args) {
					return fmt.Errorf("--%s には値を指定してください(例: --%s %s)", name, name, example)
				}
				i++
				value = args[i]
			}
			if value == "" || strings.HasPrefix(value, "-") {
				return fmt.Errorf("--%s の値が正しくありません: %q", name, value)
			}
			return nil
		}
		switch name {
		case "no-cache":
			if hasValue {
				return o, fmt.Errorf("--no-cache は値を取りません: %s", a)
			}
			o.noCache = true
		case "cross-package":
			// Values are accepted only in the forms "--cross-package=uncovered" (fast mode) and
			// "--cross-package=all" (full mode, the same as without a value). "--cross-package all"
			// is an error that points to the = form, instead of silently taking all as a pattern.
			// Conflicting modes (--cross-package=uncovered together with --cross-package) are also
			// an error.
			if hasValue && value != "all" && value != "uncovered" {
				return o, fmt.Errorf("--cross-package の値は all か uncovered だけです(省略すると全部の範囲): %s", a)
			}
			if !hasValue && i+1 < len(args) && (args[i+1] == "all" || args[i+1] == "uncovered") {
				return o, fmt.Errorf("範囲は --cross-package=%s と書いてください(--cross-package %s の %s はパッケージのパターンになります)",
					args[i+1], args[i+1], args[i+1])
			}
			uncovered := hasValue && value == "uncovered"
			if o.cross && o.uncovered != uncovered {
				return o, fmt.Errorf("--cross-package の範囲を 2 つ指定しています(全部の範囲と =uncovered)。どちらか 1 つにしてください")
			}
			o.cross, o.uncovered = true, uncovered
		case "no-infection":
			if hasValue {
				return o, fmt.Errorf("--no-infection は値を取りません: %s", a)
			}
			o.noInf = true
		case "no-progress":
			if hasValue {
				return o, fmt.Errorf("--no-progress は値を取りません: %s", a)
			}
			o.noProg = true
		case "dry-run":
			if hasValue {
				return o, fmt.Errorf("--dry-run は値を取りません: %s", a)
			}
			o.dryRun = true
		case "since":
			if err := takeValue("main"); err != nil {
				return o, err
			}
			o.since = value
		case "mutators":
			if err := takeValue("ROR,AOR"); err != nil {
				return o, err
			}
			names, err := mutators.Select(strings.Split(value, ","))
			if err != nil {
				return o, fmt.Errorf("--mutators: %w", err)
			}
			o.mutators = names
		case "exclude-files":
			if err := takeValue("'*_gen.go,internal/legacy/'"); err != nil {
				return o, err
			}
			for _, p := range strings.Split(value, ",") {
				o.excludeFiles = append(o.excludeFiles, strings.TrimSpace(p)) // the space in "a.go, b.go"
			}
		case "skip-calls":
			if err := takeValue("default,example.com/metrics.Inc"); err != nil {
				return o, err
			}
			for _, p := range strings.Split(value, ",") {
				skipCalls = append(skipCalls, strings.TrimSpace(p)) // the space in "default, example.com/obs.Inc"
			}
		case "format":
			if err := takeValue("json"); err != nil {
				return o, err
			}
			if !slices.Contains(formats, value) {
				return o, fmt.Errorf("--format: 不明な形式です: %q(%s から選んでください)", value, strings.Join(formats, ", "))
			}
			o.format = value
		case "output":
			if err := takeValue("report.json"); err != nil {
				return o, err
			}
			o.output = value
		case "min-score":
			if err := takeValue("80"); err != nil {
				return o, err
			}
			v, err := strconv.ParseFloat(value, 64)
			// ParseFloat also accepts NaN and Inf, so the range comparison rejects them.
			if err != nil || !(v >= 0 && v <= 100) {
				return o, fmt.Errorf("--min-score には 0 から 100 までの数を指定してください: %q", value)
			}
			o.minScore = v
		case "timeout":
			if err := takeValue("30s"); err != nil {
				return o, err
			}
			d, err := time.ParseDuration(value)
			if err != nil || d <= 0 {
				return o, fmt.Errorf("--timeout には 30s や 2m のような、単位の付いた正の時間を指定してください: %q", value)
			}
			o.timeout = d
		case "parallel":
			if err := takeValue("4"); err != nil {
				return o, err
			}
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 {
				return o, fmt.Errorf("--parallel には 1 以上の整数を指定してください: %q", value)
			}
			o.parallel = n
		default:
			return o, fmt.Errorf("不明なフラグです: %s", a)
		}
	}
	if skipCalls == nil {
		skipCalls = []string{mutators.SkipCallsDefault}
	}
	calls, err := mutators.ExpandSkipCalls(skipCalls)
	if err != nil {
		return o, fmt.Errorf("--skip-calls: %w", err)
	}
	o.skipCalls = calls
	if o.dryRun && o.format == "github" {
		// Annotations are for undetected mutants, so they cannot be attached to a list that has not
		// been evaluated.
		return o, fmt.Errorf("--dry-run は --format github と一緒に使えません(text か json にしてください)")
	}
	return o, nil
}

// runCmd is the run subcommand. Packages are resolved relative to the current directory.
func runCmd(args []string, stdout, stderr io.Writer, runMutation mutationRunner) int {
	opts, err := parseRunArgs(args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	// On a termination signal, cancel and kill the test binaries with all their descendants. On
	// Unix the test binaries are in other process groups, which signals sent to the terminal or to
	// our group do not reach. On Windows, closing the console or logging off arrives as SIGTERM.
	// When started with SIGHUP ignored, as by nohup, do not listen for SIGHUP (calling Notify would
	// stop ignoring it).
	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), sigs...)
	defer stop()
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	// Progress goes to stderr so that it does not pollute the results on stdout. A dry run finishes
	// quickly, so it prints none.
	var progress *runner.Progress
	var printer *progressPrinter
	if !opts.noProg && !opts.dryRun {
		progress = runner.NewProgress()
		printer = startProgress(stderr, progress)
	}
	rep, err := runMutation(ctx, runner.Config{
		Dir: dir, Patterns: opts.patterns,
		// Previous results are kept in .gomutator/ in the current directory.
		CacheDir:       filepath.Join(dir, ".gomutator"),
		NoReuse:        opts.noCache,
		CrossPackage:   opts.cross,
		CrossUncovered: opts.uncovered,
		NoInfection:    opts.noInf,
		Since:          opts.since,
		Mutators:       opts.mutators,
		Timeout:        opts.timeout,
		Parallel:       opts.parallel,
		DryRun:         opts.dryRun,
		ExcludeFiles:   opts.excludeFiles,
		SkipCalls:      opts.skipCalls,
		Progress:       progress,
		ToolVersion:    version,
	})
	// Stop before printing results, warnings, or errors (on a terminal, this clears the line).
	printer.Stop()
	if err != nil {
		fmt.Fprintf(stderr, "gomutator: %v\n", err)
		return 1
	}
	printWarnings(stderr, rep)
	if err := writeReport(ctx, stdout, dir, opts, rep); err != nil {
		fmt.Fprintf(stderr, "gomutator: %v\n", err)
		return 1
	}
	if msg := belowMinScore(rep, opts.minScore); msg != "" {
		fmt.Fprintf(stderr, "gomutator: %s\n", msg)
		return 1
	}
	return 0
}

// belowMinScore returns a one-line message if the score is below minScore. It returns an empty
// string if it is not, or if there are no mutants to score (none selected by --since, all of them
// CompileError, and so on).
func belowMinScore(rep *runner.Report, minScore float64) string {
	score, detected, scored := rep.Score()
	if scored == 0 || score >= minScore {
		return ""
	}
	return fmt.Sprintf("スコア %.1f%%(%d 個のうち検出 %d 個)が --min-score %s を下回りました",
		score, scored, detected, strconv.FormatFloat(minScore, 'f', -1, 64))
}

// printWarnings prints one warning per line.
func printWarnings(w io.Writer, rep *runner.Report) {
	for _, m := range rep.Warnings {
		fmt.Fprintf(w, "警告: %s\n", m)
	}
}

// writeReport writes the results in opts.format. If opts.output is not empty, it writes to that
// file instead of stdout.
func writeReport(ctx context.Context, stdout io.Writer, dir string, opts runOptions, rep *runner.Report) error {
	var buf bytes.Buffer
	switch opts.format {
	case "json":
		if err := report.JSON(&buf, dir, rep, version); err != nil {
			return err
		}
	case "github":
		if err := report.GitHub(&buf, dir, dirFromRoot(ctx, dir), rep); err != nil {
			return err
		}
	default:
		report.Text(&buf, dir, rep)
	}
	if opts.output == "" {
		_, err := stdout.Write(buf.Bytes())
		return err
	}
	if err := os.WriteFile(opts.output, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("結果を書き出せませんでした: %w", err)
	}
	return nil
}

// The path of the root (--show-toplevel) has its links resolved, so it cannot be compared with a
// dir that goes through a junction or a symlink. --show-prefix returns the position relative to the
// root no matter where the links are.
func dirFromRoot(ctx context.Context, dir string) string {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--show-prefix")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(out), "\r\n")
}
