package runner

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
)

// fakeToolchain は、go コマンドとテストバイナリの代わりに、テストが決めた「テストの世界」から結果を返します。
// プロセスは起こしません。判断のロジック(キャッシュ、--since、上限、ビルドの失敗の扱い)を確かめるテストに使います。
//
// ミュータントの判定は、テストごとの規則から決めます。テストは covers の関数にあるミュータントを殺します。
// ただし survive にあるものでは通り、hang にあるものでは止まりません。規則は「関数名 元→置換」で書きます
// (例: "IsAdult >=→>")。行と列を入れないので、コードを動かしても同じ規則が当たります。
// ほかのパッケージの関数(--cross-package)は「パッケージパス.関数名」で書きます。
type fakeToolchain struct {
	mu   sync.Mutex
	pkgs map[string]*fakePkg // パッケージのパス → テスト

	// list が nil でなければ go list -deps -test の代わりに呼びます。nil なら空の出力を返します
	// (go:embed のファイルも、テストだけが import するパッケージもない)。
	list func(ctx context.Context, dir string, patterns []string) ([]byte, error)
	// loader が nil でなければ、GOMUTATOR_TEST_LOAD によらず、偽の読み込み(srcLoad)の代わりに呼びます。
	// srcLoad はほかのモジュールを import できないので、replace で指すモジュールを使うテストは
	// instrument.Load を渡します。
	loader func(dir string, patterns []string) ([]*instrument.Package, error)
	// env が nil でなければ go env の代わりに呼びます。go.work を使うテストは本物を渡します。
	env func(ctx context.Context, dir string) (map[string]string, error)

	// badSites は、埋め込むとビルドが失敗する変異の場所(Site.ID)と、そのときのメッセージです。
	badSites map[int]string
	// noPos なら、ビルドが失敗したときの出力に位置を出しません(二分探索の経路を通る)。
	noPos bool
	// brokenRuntime なら、変異の場所を 1 つも埋め込まなくてもビルドが失敗します。
	brokenRuntime bool
	// onBaseline が nil でなければ、変異なしの実行の初めに、そのバイナリのパッケージを渡して呼びます。onRecord は、
	// 記録のモードの実行の初めに同じように呼びます。
	onBaseline func(pkg string)
	onRecord   func(pkg string)
	// coverFail は、カバレッジ用のビルド("build")か、テストの一覧の取得("list")が失敗するパッケージです
	// (go かテストバイナリが 0 でない終了コードで終わる)。"build-start" と "list-start" は、終了コードでない
	// エラー(go やテストバイナリを起動できない)で失敗します。
	coverFail map[string]string
	// onCover が nil でなければ、カバレッジ用のビルドの初めに、そのパッケージを渡して呼びます。
	onCover func(ctx context.Context, pkg string)

	bins     map[string]string   // 切り替え用のバイナリのパス → パッケージのパス
	wrapped  map[string]bool     // 切り替え用のバイナリのパス → map の range を包んだ overlay でビルドしたか
	covPkgs  map[string]string   // カバレッジ用のバイナリのパス → パッケージのパス
	covLinks map[string][]string // カバレッジ用のバイナリのパス → 計測するパッケージ(-coverpkg)
	dirs     map[string]string   // 読み込んだパッケージのパス → ディレクトリ

	// 記録
	coverBuilds, switchBuilds []string // ビルドしたパッケージ
	runs                      []fakeRun
	measureParallel           []int // カバレッジの測定に渡された同時に実行する数
	baselines                 []fakeBaseline
	records                   []string       // 記録のモードの実行(「パッケージ テスト名」)
	recordCalls               map[string]int // 「パッケージ テスト名」→ 記録した回数(Run をまたいで数える)
	naturalCalls              map[string]int // 「パッケージ テスト名」→ 自然の順で記録した回数(1 回目と 2 回目を分ける)
}

// fakeBaseline は変異なしの実行 1 回の記録です。
type fakeBaseline struct {
	pkg  string // テストバイナリのパッケージ
	args string // テストバイナリに渡した引数(全テストなら空)
}

type fakePkg struct {
	tests []*fakeTest
}

type fakeTest struct {
	name   string
	covers []string // 通る関数の名前(メソッドはレシーバーを付けない)
	alone  bool     // 単独で実行すると失敗する(全テストを順に実行すると通る)
	broken bool     // 変異がなくても失敗する(単独でも、変異なしの実行でも)
	// baselineBroken は、変異なしの実行(テストバイナリで並べて実行する)でだけ失敗します(カバレッジの測定では通る)。
	baselineBroken bool
	// after が空でなければ、同じ実行の中で、テスト after のあとに動くと失敗します(テストどうしの順の依存。
	// 単独では通るので、カバレッジの測定では通る)。変異なしの実行でも、ミュータントの実行でも同じです。
	after string
	// dirties、cleans、failsIfDirty は、テストどうしの状態です(同じ実行の中で)。dirties のテストは状態を汚し、
	// cleans のテストは戻し、failsIfDirty のテストは汚れていると落ちます(変異と関係なく。変異なしの実行でも、
	// ミュータントの実行でも同じ)。単独と、宣言の順に全部を実行したときは通るように置きます。
	dirties, cleans, failsIfDirty bool
	// dirtiesUnder は、そのミュータント(「関数名 元→置換」)を有効にしたときだけ状態を汚すミュータントです(変異の効き目を、
	// 感染しない cleans のテストが打ち消す形)。
	dirtiesUnder []string
	// soloBroken は、切り替え用のバイナリで、このテストだけを実行すると落ちます(カバレッジの測定と、ほかのテストと
	// 一緒の実行では通る。単独で不安定なテストの代わり)。
	soloBroken bool
	// coverFlaky は、カバレッジの測定の 1 回目だけ落ち、測定のあとの確かめ直しでは通ることです(並列の測定の負荷で
	// 揺れたテストの代わり。coverage.Map.Retried に入り、カバレッジは普通に持つ)。
	coverFlaky bool
	// coverFlakyTook は、coverFlaky のテストの、測定の 1 回目(落ちた回)の時間です(took は確かめ直しの回の時間)。
	coverFlakyTook time.Duration
	// failName が空でなければ、このテストが落ちたときの出力の最初の「--- FAIL:」の名前です(テストが起動した子プロセスの
	// go test の出力が混ざる形)。
	failName string
	// weak なら、通る関数のミュータントを 1 つも検出しません(カバレッジだけを持つ)。
	weak    bool
	survive []string // このテストが殺さないミュータント(「関数名 元→置換」)
	hang    []string // このテストが止まらなくなるミュータント
	// 記録のモード(感染)の指定です。何も指定しなければ、テストはどのミュータントにも感染します(通るテストを
	// すべて実行する、前の方式と同じ実行になる)。ミュータントを有効にした実行の結果(survive、hang、weak)とは
	// 独立です(「実行したら落ちるが、感染しないと記録されたテスト」も置ける)。
	uninfected []string // 感染しないミュータント(「関数名 元→置換」。ほかのパッケージは「パッケージパス.関数名 元→置換」)
	firstOnly  []string // 記録のうち、自然の順の 1 回目だけ感染するミュータント
	secondOnly []string // 記録のうち、自然の順の 2 回目だけ感染するミュータント
	// orderOnly は、記録のうち、map の順を変えた回(昇順と降順)だけ感染するミュータントです(2 要素の map の順で
	// 決まる場所の代わり。自然の順の 2 回はたまたま同じ順を見た)。
	orderOnly  []string
	recordFail bool // 記録の実行が落ちる(時間切れや記録を読めないときと同じく、record は nil を返す)
	// recordFailPass が 1 から 4 なら、記録のうちその回だけが落ちます(ほかの回は感染の指定どおり。3 と 4 は昇順と
	// 降順の回)。
	recordFailPass int
	// noMap なら、記録のどの回でも包んだ map の range に来ません(map の行を書かない)。mapOnly が 1 か 2 なら、自然の順の
	// その回だけ来ます(順を変えた回は来る)。どちらもなければ、どの回でも来ます。
	noMap   bool
	mapOnly int
	// aloneHang は、切り替え用のバイナリで、変異なしにこのテストだけを実行すると止まらないことです(上限まで待って
	// 止められる。単独の確かめの時間切れの代わり)。
	aloneHang bool
	// wrapBroken は、map の range を包んだ overlay でビルドした切り替え用のバイナリでは、変異なしの実行でも、記録でも、
	// 単独の確かめでも、ミュータントの実行でも落ちることです(呼び出し元の関数の名前を見るテストの代わり)。
	wrapBroken bool
	// took は、カバレッジの測定で測ったことにする時間と、ミュータントを有効にした実行で足す時間です
	// (待たない)。
	took time.Duration
	// runTook が 0 でなければ、切り替え用のバイナリでの時間です(ミュータントを有効にした実行で足す時間と、変異なしに
	// このテストだけを実行したとき(単独の確かめと記録)の時間)。カバレッジの測定は took のままです。計装の重い
	// テストで、測定のバイナリより判定のバイナリが遅い世界の代わりです。
	runTook time.Duration
	// recordTook が 0 でなければ、記録のモードでの時間です(記録の起動が返す時間)。記録のモードは、場所ごとに
	// ミュータントの値も計算するので、計装の重いテストでは素の切り替え用のバイナリより何倍も遅くなります。
	recordTook time.Duration
}

// runTime は、切り替え用のバイナリでの時間です(runTook、なければ took)。
func (t *fakeTest) runTime() time.Duration {
	return cmp.Or(t.runTook, t.took)
}

// recordTime は、記録のモードでの時間です(recordTook、なければ runTime)。
func (t *fakeTest) recordTime() time.Duration {
	return cmp.Or(t.recordTook, t.runTime())
}

// fakeRun はミュータントの実行 1 回の記録です。
type fakeRun struct {
	key   string // MutantKey
	name  string // 「関数名 行:元→置換」
	src   string // 実行したテストバイナリのパッケージ
	tests string // 実行したテスト。全テストなら "*"
	limit time.Duration
}

// fakeRunTime は、偽のテストバイナリの 1 回の実行にかかる時間です。上限がこれ以下なら Timeout にします。
const fakeRunTime = time.Millisecond

// fakeBaselineTime は、偽の変異なしの実行にかかる時間です(既定の上限は 3 倍に 5 秒を足した値)。
const fakeBaselineTime = 100 * time.Millisecond

func newFake(pkgs map[string][]*fakeTest) *fakeToolchain {
	f := &fakeToolchain{pkgs: map[string]*fakePkg{}, bins: map[string]string{}, covPkgs: map[string]string{},
		covLinks: map[string][]string{}, dirs: map[string]string{}}
	for p, tests := range pkgs {
		f.pkgs[p] = &fakePkg{tests: tests}
	}
	return f
}

// test は、パッケージ pkg のテスト name を返します(世界を書き換えるため)。
func (f *fakeToolchain) test(pkg, name string) *fakeTest {
	for _, t := range f.pkgs[pkg].tests {
		if t.name == name {
			return t
		}
	}
	panic("偽のテストがありません: " + pkg + " " + name)
}

// takeRuns は、前回の呼び出しからあとに実行したミュータントを、「関数名 行:元→置換」の並べた形で返し、記録を消します。
func (f *fakeToolchain) takeRuns() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	// 判定はテスト 1 本ずつの起動になったので、ミュータントとテスト元の組ごとに 1 つにまとめる(実行したかどうかを見る)。
	var out []string
	seen := map[string]bool{}
	for _, r := range f.runs {
		if k := r.key + " " + r.src; !seen[k] {
			seen[k] = true
			out = append(out, r.name)
		}
	}
	sort.Strings(out)
	f.runs = nil
	f.coverBuilds, f.switchBuilds = nil, nil
	return out
}

// load は、go コマンドを起こさずに読み込みます(srcLoad)。環境変数 GOMUTATOR_TEST_LOAD で変えられます。
//   - go: 本物の instrument.Load を使う(偽の読み込みのせいでテストの結果が変わらないかを比べるため)
//   - check: 両方で読み、結果が食い違えばエラーにする(偽のテストが読むすべてのモジュールで確かめるため)
func (f *fakeToolchain) load(dir string, patterns []string) ([]*instrument.Package, error) {
	var pkgs []*instrument.Package
	var err error
	switch {
	case f.loader != nil:
		pkgs, err = f.loader(dir, patterns)
	case os.Getenv("GOMUTATOR_TEST_LOAD") == "go":
		pkgs, err = instrument.Load(dir, patterns)
	case os.Getenv("GOMUTATOR_TEST_LOAD") == "check":
		pkgs, err = checkedLoad(dir, patterns)
	default:
		pkgs, err = srcLoad(dir, patterns)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range pkgs {
		f.dirs[p.PkgPath] = p.Dir
	}
	return pkgs, err
}

func (f *fakeToolchain) goEnv(ctx context.Context, dir string) (map[string]string, error) {
	if f.env != nil {
		return f.env(ctx, dir)
	}
	return map[string]string{"GOVERSION": "go1.fake", "GOOS": "windows", "GOARCH": "amd64"}, nil
}

func (f *fakeToolchain) listDeps(ctx context.Context, dir string, patterns []string) ([]byte, error) {
	if f.list != nil {
		return f.list(ctx, dir, patterns)
	}
	return nil, nil
}

func (f *fakeToolchain) buildCover(ctx context.Context, _, pkgPath string, coverPkgs []string, out string) error {
	if f.onCover != nil {
		f.onCover(ctx, pkgPath)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.coverBuilds = append(f.coverBuilds, pkgPath)
	if err := ctx.Err(); err != nil {
		// 本物は go を止めるので、0 でない終了コードで終わる。
		return fmt.Errorf("%s のカバレッジ用テストバイナリをビルドできませんでした: %w", pkgPath, fakeExit{})
	}
	switch f.coverFail[pkgPath] {
	case "build":
		return fmt.Errorf("%s のカバレッジ用テストバイナリをビルドできませんでした: %w", pkgPath, fakeExit{})
	case "build-start":
		return fmt.Errorf("%s のカバレッジ用テストバイナリをビルドできませんでした: go を起動できません", pkgPath)
	}
	f.covPkgs[out] = pkgPath
	f.covLinks[out] = slices.Clone(coverPkgs)
	return nil
}

// siteRE は、変換後のファイルで変異の場所を包んだヘルパーの呼び出しです。最初の引数がその場所の ID です。
var siteRE = regexp.MustCompile(`_gomutator_[a-z]+(?:\[[^\]]*\])?\((\d+)\b`)

func (f *fakeToolchain) buildSwitch(_ context.Context, _, pkgPath, overlay, out string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.switchBuilds = append(f.switchBuilds, pkgPath)
	b, err := os.ReadFile(overlay)
	if err != nil {
		return "", err
	}
	var o struct{ Replace map[string]string }
	if err := json.Unmarshal(b, &o); err != nil {
		return "", err
	}
	// コンパイラと同じく、変換後のファイルのパスと行と列でエラーを出す。
	var errs []string
	dsts := make([]string, 0, len(o.Replace))
	for _, dst := range o.Replace {
		dsts = append(dsts, dst)
	}
	sort.Strings(dsts)
	seq := false
	for _, dst := range dsts {
		src, err := os.ReadFile(dst)
		if err != nil {
			return "", err
		}
		seq = seq || strings.Contains(string(src), "_gomutator_seq(")
		for _, m := range siteRE.FindAllSubmatchIndex(src, -1) {
			var id int
			fmt.Sscan(string(src[m[2]:m[3]]), &id)
			msg, bad := f.badSites[id]
			if !bad {
				continue
			}
			line := 1 + strings.Count(string(src[:m[0]]), "\n")
			col := m[0] - strings.LastIndex(string(src[:m[0]]), "\n")
			errs = append(errs, fmt.Sprintf("%s:%d:%d: %s", dst, line, col, msg))
		}
	}
	if f.brokenRuntime {
		errs = append(errs, "ランタイムファイルとテストファイルの識別子が衝突しています")
	}
	if len(errs) == 0 {
		f.bins[out] = pkgPath
		if f.wrapped == nil {
			f.wrapped = map[string]bool{}
		}
		f.wrapped[out] = seq
		return "", nil
	}
	if f.noPos {
		errs = []string{"位置のないエラー"}
	}
	return "# " + pkgPath + "\n" + strings.Join(errs, "\n") + "\n", fmt.Errorf("%s: %w", pkgPath, errBuildFailed)
}

func (f *fakeToolchain) measure(_ context.Context, bin, pkgDir, _ string, parallel int) (*coverage.Map, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.measureParallel = append(f.measureParallel, parallel)
	if parallel < 1 {
		// 本物は容量 0 のセマフォで待ち、1 本も起動できないので、ここでわかるように失敗させる。
		return nil, fmt.Errorf("同時に実行する数が %d です", parallel)
	}
	pkgPath := f.covPkgs[bin]
	p := f.pkgs[pkgPath]
	if p == nil {
		return nil, fmt.Errorf("偽のパッケージがありません: %s", pkgPath)
	}
	switch f.coverFail[pkgPath] {
	case "list":
		return nil, fmt.Errorf("テストの一覧を取れませんでした: %w", fakeExit{})
	case "list-start":
		return nil, fmt.Errorf("テストの一覧を取れませんでした: テストバイナリを起動できません")
	}
	// -coverpkg にパターンが来たら(coverPkgs が、リンク先をつなぐと長すぎるときに渡す)、本物と同じく、
	// 読み込んだパッケージすべてを計測する(偽のテストはパターンを ./... に限る)。
	var links []string
	for _, q := range f.covLinks[bin] {
		if _, ok := f.dirs[q]; ok || q == pkgPath {
			links = append(links, q)
			continue
		}
		if q != "./..." {
			return nil, fmt.Errorf("偽の -coverpkg に知らないパターンが来ました: %s", q)
		}
		links = append(links, slices.Sorted(maps.Keys(f.dirs))...)
	}
	slices.Sort(links)
	links = slices.Compact(links)
	var funcs []fakeFunc
	for _, q := range links {
		dir := f.dirs[q]
		if q == pkgPath {
			dir = pkgDir
		}
		fs, err := funcBodies(dir, q)
		if err != nil {
			return nil, err
		}
		funcs = append(funcs, fs...)
	}
	var names, failed, retried []string
	first := map[string]time.Duration{}
	profiles := map[string][]coverage.Block{}
	durations := map[string]time.Duration{}
	for _, t := range p.tests {
		names = append(names, t.name)
		durations[t.name] = t.took
		if t.alone || t.broken {
			failed = append(failed, t.name)
			continue
		}
		if t.coverFlaky {
			retried = append(retried, t.name)
			first[t.name] = t.coverFlakyTook
		}
		for _, fn := range funcs {
			b := fn.block
			if t.coversFunc(pkgPath, fn.pkg, fn.name) {
				b.Count = 1
			}
			profiles[t.name] = append(profiles[t.name], b)
		}
	}
	m := coverage.NewMap(names, profiles)
	m.Failed = failed
	m.Retried = retried
	m.RetriedFirst = first
	m.Parallel = parallel
	m.Durations = durations
	return m, nil
}

type fakeFunc struct {
	pkg, name string
	block     coverage.Block
}

// funcBodies は、dir のテストでない Go ファイルの関数ごとに、本体を 1 つのブロックにして返します。
func funcBodies(dir, pkgPath string) ([]fakeFunc, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	var out []fakeFunc
	fset := token.NewFileSet()
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			s, e := fset.Position(fd.Body.Lbrace), fset.Position(fd.Body.Rbrace)
			out = append(out, fakeFunc{pkgPath, fd.Name.Name, coverage.Block{
				File: path.Join(pkgPath, filepath.Base(file)), StartLine: s.Line, StartCol: s.Column,
				EndLine: e.Line, EndCol: e.Column + 1, NumStmt: 1,
			}})
		}
	}
	return out, nil
}

// fakeExit は、本物の Baseline と同じく、テストバイナリの終了コードのエラー(*exec.ExitError)を包みます。
// 文には何も足しません。
type fakeExit struct{}

func (fakeExit) Error() string { return "" }
func (fakeExit) Unwrap() error { return &exec.ExitError{} }

func (f *fakeToolchain) baseline(ctx context.Context, bin, _ string, args []string) (time.Duration, error) {
	if f.onBaseline != nil {
		f.onBaseline(f.binPkg(bin))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if ctx.Err() != nil {
		// 本物は、取り消しでテストバイナリを止めると、終了コードのエラーを errBaselineFailed で包んで返す。
		return 0, fmt.Errorf("%w: exit status 1%w", errBaselineFailed, fakeExit{})
	}
	var run *regexp.Regexp
	for _, a := range args {
		if pat, ok := strings.CutPrefix(a, "-test.run="); ok {
			run = regexp.MustCompile(pat)
		}
	}
	f.baselines = append(f.baselines, fakeBaseline{pkg: f.bins[bin], args: strings.Join(args, " ")})
	if p := f.pkgs[f.bins[bin]]; p != nil && run != nil {
		var only *fakeTest
		n := 0
		for _, t := range p.tests {
			if run.MatchString(t.name) {
				only, n = t, n+1
			}
		}
		if n == 1 && only.aloneHang {
			// 止まらない。上限(ctx)まで待つあいだは、ほかの偽の実行を止めないよう鍵を外す。
			f.mu.Unlock()
			<-ctx.Done()
			f.mu.Lock()
			return 0, fmt.Errorf("%w: exit status 1%w", errBaselineFailed, fakeExit{})
		}
	}
	took := fakeBaselineTime
	if p := f.pkgs[f.bins[bin]]; p != nil {
		ran := map[string]bool{}
		dirty := false
		var selected []*fakeTest
		for _, t := range p.tests {
			if run == nil || run.MatchString(t.name) {
				selected = append(selected, t)
			}
		}
		if run != nil && len(selected) == 1 {
			took = selected[0].runTime() // テスト 1 本だけの実行(単独の確かめ)は、そのテストの時間
		} else {
			// 全テストの実行は、切り替え用のバイナリでの時間(runTook)を持つテストの時間の和か、fakeBaselineTime の長いほう
			// (runTook を持つテストのない世界では、前と同じ fakeBaselineTime)
			var sum time.Duration
			for _, t := range selected {
				sum += t.runTook
			}
			took = max(took, sum)
		}
		for _, t := range selected {
			if t.broken || t.baselineBroken || t.soloBroken && len(selected) == 1 || t.after != "" && ran[t.after] || t.failsIfDirty && dirty ||
				t.wrapBroken && f.wrapped[bin] {
				return 0, fmt.Errorf("%w: exit status 1\n--- FAIL: %s (0.00s)%w", errBaselineFailed, t.name, fakeExit{})
			}
			ran[t.name] = true
			dirty = (dirty || t.dirties) && !t.cleans
		}
	}
	return took, nil
}

func (f *fakeToolchain) binPkg(bin string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bins[bin]
}

// fakeVerdict は、テスト 1 つをミュータントを有効にして実行した結果です。
type fakeVerdict int

const (
	fakePass fakeVerdict = iota
	fakeFail
	fakeHang
)

// fakeInfections は、偽のテスト 1 つの記録 1 回分です。
type fakeInfections struct {
	t    *fakeTest
	src  string
	pass int // 1 から 4(passOrders の順)
}

func (r fakeInfections) reachedMap() bool {
	switch {
	case r.t.noMap:
		return false
	case r.t.mapOnly != 0:
		return r.pass == r.t.mapOnly || r.pass > 2
	}
	return true
}

func (r fakeInfections) infects(m instrument.Mutant) bool {
	name := mutantName(m)
	if m.PkgPath != r.src {
		name = m.PkgPath + "." + name
	}
	switch {
	case slices.Contains(r.t.uninfected, name):
		return false
	case slices.Contains(r.t.firstOnly, name):
		return r.pass == 1
	case slices.Contains(r.t.secondOnly, name):
		return r.pass == 2
	case slices.Contains(r.t.orderOnly, name):
		return r.pass > 2
	}
	return true
}

func (f *fakeToolchain) record(ctx context.Context, bin, _, test, file, order string, _ time.Duration) (infections, time.Duration, error) {
	if f.onRecord != nil {
		f.onRecord(f.binPkg(bin))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if file == "" {
		return nil, 0, fmt.Errorf("記録のファイルがありません")
	}
	src, ok := f.bins[bin]
	if !ok {
		return nil, 0, fmt.Errorf("ビルドしていない切り替え用のバイナリです: %s", bin)
	}
	key := src + " " + test
	f.records = append(f.records, key)
	if f.recordCalls == nil {
		f.recordCalls = map[string]int{}
	}
	f.recordCalls[key]++
	// 回は順で決める(passOrders)。自然の順の 1 回目を全部終えてから残りを始めるので、2 回目以降は同じテストの回
	// どうしの順が入れ替わりうる。自然の順の 2 回は、自然の順の呼び出しの数で分ける(Run をまたいで交互)。
	var pass int
	switch order {
	case "asc", "desc":
		pass = slices.Index(passOrders[:], order) + 1
	case "":
		if f.naturalCalls == nil {
			f.naturalCalls = map[string]int{}
		}
		f.naturalCalls[key]++
		pass = (f.naturalCalls[key]-1)%2 + 1
	default:
		return nil, 0, fmt.Errorf("不明な map の順 %q です", order)
	}
	for _, t := range f.pkgs[src].tests {
		if t.name != test {
			continue
		}
		if t.recordFail || t.broken || t.soloBroken || t.baselineBroken || t.aloneHang || t.recordFailPass == pass || t.wrapBroken && f.wrapped[bin] {
			return nil, t.recordTime(), nil
		}
		return fakeInfections{t: t, src: src, pass: pass}, t.recordTime(), nil
	}
	return nil, 0, fmt.Errorf("偽のテストがありません: %s", key)
}

// mutantName は、規則に書く「関数名 元→置換」です。
func mutantName(m instrument.Mutant) string {
	return m.Scope[strings.LastIndex(m.Scope, " ")+1:] + " " + m.Original + "→" + m.Replacement
}

// coversFunc は、テスト元 src のテスト t が、パッケージ pkg の関数 fn を通るかを返します。
func (t *fakeTest) coversFunc(src, pkg, fn string) bool {
	return pkg == src && slices.Contains(t.covers, fn) || slices.Contains(t.covers, pkg+"."+fn)
}

// verdict は、テスト元 src のテスト t を、ミュータント m を有効にして実行した結果です。
func (t *fakeTest) verdict(src string, m instrument.Mutant) fakeVerdict {
	fn := m.Scope[strings.LastIndex(m.Scope, " ")+1:]
	name := mutantName(m)
	if m.PkgPath != src {
		name = m.PkgPath + "." + name
	}
	switch {
	case !t.coversFunc(src, m.PkgPath, fn), t.weak:
		return fakePass
	case slices.Contains(t.hang, name):
		return fakeHang
	case slices.Contains(t.survive, name):
		return fakePass
	}
	return fakeFail
}

func (f *fakeToolchain) runMutant(_ context.Context, bin, _ string, m instrument.Mutant, args []string, timeout time.Duration) (Status, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	src, ok := f.bins[bin]
	if !ok {
		return 0, "", fmt.Errorf("ビルドしていない切り替え用のバイナリです: %s", bin)
	}
	p := f.pkgs[src]
	if p == nil {
		return 0, "", fmt.Errorf("偽のパッケージがありません: %s", src)
	}
	var run *regexp.Regexp
	failfast := false
	for _, a := range args {
		switch {
		case a == "-test.failfast":
			failfast = true
		case strings.HasPrefix(a, "-test.run="):
			run = regexp.MustCompile(strings.TrimPrefix(a, "-test.run="))
		default:
			return 0, "", fmt.Errorf("偽のテストバイナリが知らない引数です: %s", a)
		}
	}
	var selected []*fakeTest
	var names []string
	for _, t := range p.tests {
		if run == nil || run.MatchString(t.name) {
			selected = append(selected, t)
			names = append(names, t.name)
		}
	}
	rec := fakeRun{key: m.Key, name: fmt.Sprintf("%s %d:%s→%s", m.Scope[strings.LastIndex(m.Scope, " ")+1:], m.Pos.Line, m.Original, m.Replacement), src: src, tests: "*", limit: timeout}
	if run != nil {
		rec.tests = strings.Join(names, ",")
	}
	f.runs = append(f.runs, rec)
	took := fakeRunTime
	for _, t := range selected {
		took += t.runTime()
	}
	if timeout <= took {
		return Timeout, "", nil
	}
	// テストはテストの順に 1 つずつ動く。止まらないテストに来たら、そこから先には進まない。
	killedBy := ""
	ran := map[string]bool{}
	dirty := false
	name := mutantName(m)
	if m.PkgPath != src {
		name = m.PkgPath + "." + name
	}
	for _, t := range selected {
		v := t.verdict(src, m)
		if t.after != "" && ran[t.after] || t.failsIfDirty && dirty || t.soloBroken && len(selected) == 1 || t.wrapBroken && f.wrapped[bin] {
			v = fakeFail // 順の依存か、汚れた状態か、単独で不安定か、包みのせいで、変異と関係なく落ちる
		}
		ran[t.name] = true
		dirty = (dirty || t.dirties || slices.Contains(t.dirtiesUnder, name)) && !t.cleans
		switch v {
		case fakeHang:
			return Timeout, "", nil
		case fakeFail:
			if killedBy == "" {
				killedBy = cmp.Or(t.failName, t.name)
			}
			if failfast {
				return Killed, killedBy, nil
			}
		}
	}
	if killedBy != "" {
		return Killed, killedBy, nil
	}
	return Survived, "", nil
}
