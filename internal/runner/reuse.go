package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/identity"
	"github.com/ethiner/gomutator/internal/instrument"
)

func statusFromString(s string) (Status, bool) {
	for _, st := range []Status{Killed, Survived, Timeout, NoCoverage, CompileError} {
		if st.String() == s {
			return st, true
		}
	}
	return 0, false
}

// fingerprints は、各パッケージが前回と同じかを判定するためのハッシュと、テストのハッシュを返します。
//
// パッケージのハッシュには、環境(env)、テストでないソースのトップレベルの宣言すべて(正規化した AST。ミュータントの
// ない宣言も含む)、テストファイルと testdata、今回読み込んだ import 先のパッケージのハッシュを
// 含めます。import 先からは、テストを除いたコードの部分だけを使います(import 先のテストを
// 変えても、import する側の結果は変わらないため)。import 先の code には、その import 先の code も入るので、
// 奥のパッケージの変更も伝わります。
//
// import をたどる連鎖は、今回読み込んだパッケージの中しか進めません。連鎖が届かないローカルの依存
// (読み込んでいないパッケージと、その奥にしかない読み込んだパッケージ)は、go list の推移的な依存から選び、
// ファイルの中身のハッシュを足します(unreached)。足すものがなければ、ハッシュは足さないときと同じです。
// 標準ライブラリと外部モジュールのファイルは含めません。外部モジュールは、go が選んだ版を depHashes が入れます。
//
// ソースの AST だけでは追えないもの(cgo の Go ファイル、go:embed のファイル、Go 以外のソース、モジュールの版、
// テストだけが import するローカルのパッケージ)は depHashes で求めて足します。パッケージのモジュールの言語の版も足します。
//
// --cross-package のとき(sources.cross。sources が nil なら付けないとき)は、印(cross)を足し、B をリンクするほかのテスト元 A があれば、A のコード
// (読み込んだものは code、読み込んでいないものはファイルのハッシュ)と、A のテストファイルと testdata も足します
// (A のテストは B の判定に使うため)。読み込んでいないテスト元のテストのハッシュも返します。テスト元 A のコードの
// ハッシュのうち A 自身の部分(読み込んだものは own、import 先を含めない)は A の testSource にも入れ(code)、
// testHashesFor が、B の判定に使う A のテストのハッシュに足します。
// フラグを付けなければ、どちらも足さないので、ハッシュは付けないときのままです。
func fingerprints(deps depSums, pkgs []*instrument.Package, env string, sources *sourceSet) (map[string]string, map[string]map[string]string, error) {
	own := map[string]string{}      // テストでないソースだけ
	testsAll := map[string]string{} // テストファイルと testdata
	tests := map[string]map[string]string{}
	byPath := map[string]*instrument.Package{}
	for _, p := range pkgs {
		byPath[p.PkgPath] = p
		// 宣言をどのファイルに置くかによらないよう、トップレベルの宣言のハッシュと import を
		// 並べ替えてからまとめる。関数を別のファイルへ移しても変わらない。
		var decls []string
		for _, f := range p.Files {
			for _, d := range f.Decls {
				if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT {
					for _, s := range g.Specs {
						decls = append(decls, "import "+identity.HashNode(s))
					}
					continue
				}
				decls = append(decls, identity.HashNode(d))
			}
		}
		sort.Strings(decls)
		// 言語の版(go.mod の go の行)はパッケージのコードの意味を変えるので、import する側に伝わるコードの
		// 部分と、このパッケージのテストをすべてやり直させるテストの共通部分の両方に入れる。ワークスペースでは
		// go.mod を環境のキーに入れないので、読み込んだパッケージの言語の版はここでしか追えない。
		lang := "go " + p.GoVersion
		parts := append([]string{env, p.PkgPath, p.Name, lang, "files " + deps.code[p.PkgPath]}, decls...)
		th, all, err := cache.TestHashes(p.Dir, identity.Hash(lang, deps.tests[p.PkgPath]))
		if err != nil {
			return nil, nil, err
		}
		tests[p.PkgPath] = th
		testsAll[p.PkgPath] = all
		own[p.PkgPath] = identity.Hash(parts...)
	}
	unreached, err := unreachedDeps(deps.local, byPath)
	if err != nil {
		return nil, nil, err
	}
	// code は、テストでないソースと、import 先の code と、連鎖が届かない依存をまとめたものです。
	code := map[string]string{}
	var codeFP func(p *instrument.Package) string
	codeFP = func(p *instrument.Package) string {
		if h, ok := code[p.PkgPath]; ok {
			return h
		}
		parts := []string{own[p.PkgPath]}
		var imps []string
		for _, imp := range p.Types.Imports() {
			imps = append(imps, imp.Path())
		}
		sort.Strings(imps)
		for _, path := range imps {
			if q, ok := byPath[path]; ok {
				parts = append(parts, path, codeFP(q))
			}
		}
		if u, ok := unreached[p.PkgPath]; ok {
			// import のパスは空白を含まないので、import 先の組と取り違えない。
			parts = append(parts, " unreached", u)
		}
		code[p.PkgPath] = identity.Hash(parts...)
		return code[p.PkgPath]
	}
	// srcCode は、テスト元のテストでないコードです(--cross-package)。
	srcCode := map[string]string{}
	cross := sources != nil && sources.cross
	if cross {
		for _, s := range sources.sorted {
			if q, ok := byPath[s.path]; ok {
				srcCode[s.path] = codeFP(q)
				continue
			}
			// 読み込んでいないテスト元(テストファイルだけのパッケージなど)。言語の版も入れる。
			lp, ok := deps.local[s.path]
			if !ok {
				continue
			}
			h, err := lp.hashSource()
			if err != nil {
				return nil, nil, err
			}
			srcCode[s.path] = h
			th, all, err := cache.TestHashes(s.dir, identity.Hash("go "+s.goVersion, deps.tests[s.path]))
			if err != nil {
				return nil, nil, err
			}
			tests[s.path] = th
			testsAll[s.path] = all
		}
	}
	if cross {
		// testHashesFor が足すのは、テスト元自身のコードだけです(import 先を入れない)。import 先を入れると、
		// ファイルを変えずにパターンを替えただけで(import 先を読み込むかどうかで表し方が変わる)、ほかの
		// テスト元で判定した結果を実行し直すことになるためです。自分のパッケージのテストが呼び出し先の編集を
		// 追わないのと同じ近似です。読み込んでいないテスト元は、もともと自分のファイルのハッシュです。
		for _, s := range sources.sorted {
			if _, ok := byPath[s.path]; ok {
				s.code = own[s.path]
			} else {
				s.code = srcCode[s.path]
			}
		}
	}
	fps := map[string]string{}
	for _, p := range pkgs {
		parts := []string{codeFP(p), testsAll[p.PkgPath]}
		if cross {
			// フラグや範囲を付け替えたら、1 段目では使い回さない。全部の範囲の印は、範囲を分ける前と同じ cross。
			parts = append(parts, "cross")
			if !sources.all {
				parts = append(parts, "uncovered")
			}
			for _, s := range sources.linking(p.PkgPath) {
				if s.path != p.PkgPath {
					parts = append(parts, s.path, srcCode[s.path], testsAll[s.path])
				}
			}
		}
		fps[p.PkgPath] = identity.Hash(parts...)
	}
	return fps, tests, nil
}

// testHashesFor は、パッケージ pkg のミュータントの判定に使うテスト元 sources のテストのハッシュを、
// MutantResult.Tests と同じ形(pkg のテストは名前だけ、ほかは「パッケージパス.テスト名」)から引けるようにします。
// tests が nil(キャッシュを使わない)なら nil です。
//
// ほかのテスト元 A のテストのハッシュには、A 自身のテストでないコードのハッシュ(fingerprints が入れる testSource.code。
// import 先は含めない)を足します。A のコード(B を呼ぶ A.F など)を変えると、A のテストが B をどう使うかが変わるので、
// A のテストで判定した B の結果を使い回さないためです(安全な側。自分のパッケージのテストには足さないので、
// フラグなしでは変わらない)。A の import 先(B 自身を含む)の編集は追いません(自分のパッケージのテストと同じ近似)。
func testHashesFor(tests map[string]map[string]string, pkg string, sources []*testSource) map[string]string {
	if tests == nil {
		return nil
	}
	if len(sources) == 0 || len(sources) == 1 && sources[0].path == pkg {
		return tests[pkg]
	}
	out := map[string]string{}
	for _, s := range sources {
		for name, h := range tests[s.path] {
			if s.path != pkg {
				h = identity.Hash(h, " code", s.code)
			}
			out[s.testName(pkg, name)] = h
		}
	}
	return out
}

// unreachedDeps は、読み込んだパッケージ(loaded)ごとに、import をたどる連鎖が届かないローカルの依存の
// ファイルのハッシュを返します。足すものがないパッケージは返しません。
//
// 連鎖が届くのは、読み込んだパッケージの import だけをたどって行けるパッケージです(fingerprints の codeFP と同じ)。
// local は depHashes が go list から作ったもので、推移的な依存(Deps)を持ちます。空なら何も返しません。
func unreachedDeps(local map[string]*listedPkg, loaded map[string]*instrument.Package) (map[string]string, error) {
	reached := map[string]map[string]bool{}
	var reach func(p *instrument.Package) map[string]bool
	reach = func(p *instrument.Package) map[string]bool {
		if r, ok := reached[p.PkgPath]; ok {
			return r
		}
		r := map[string]bool{}
		for _, imp := range p.Types.Imports() {
			if q, ok := loaded[imp.Path()]; ok {
				r[q.PkgPath] = true
				maps.Copy(r, reach(q))
			}
		}
		reached[p.PkgPath] = r
		return r
	}
	sums := map[string]string{} // ファイルのハッシュ。読むのは 1 パッケージにつき 1 回
	out := map[string]string{}
	for path, p := range loaded {
		lp, ok := local[path]
		if !ok {
			continue
		}
		r := reach(p)
		var parts []string
		for _, d := range slices.Sorted(slices.Values(lp.Deps)) {
			q, ok := local[d]
			if !ok || d == path || r[d] {
				continue
			}
			h, ok := sums[d]
			if !ok {
				var err error
				if h, err = q.hashSource(); err != nil {
					return nil, err
				}
				sums[d] = h
			}
			parts = append(parts, d, h)
		}
		if len(parts) > 0 {
			out[path] = identity.Hash(parts...)
		}
	}
	return out, nil
}

// reuseAll は、mutants の結果を前回の記録から作ります(1 段目)。どれか 1 つでも、記録がないか、
// 記録のパッケージのハッシュが今回の fp と違うか、今回の上限 timeout が Timeout の記録の上限より長いか、
// 感染で選ばない回(noInfection)で記録が感染で絞って出したもの(Narrowed)なら、ok は false です。
// すでに外した変異の場所(excluded。前のパッケージのビルドで外したもの)は、記録を見ずに CompileError にします。
func reuseAll(mutants []instrument.Mutant, prev *cache.Package, excluded map[int]string, fp string, timeout time.Duration, noInfection bool) ([]MutantResult, bool) {
	results := make([]MutantResult, len(mutants))
	for i, m := range mutants {
		if reason, ok := excluded[m.Site]; ok {
			results[i] = MutantResult{Mutant: m, Status: CompileError, Reason: reason}
			continue
		}
		e, ok := prev.Mutants[m.Key]
		if !ok || e.Fingerprint != fp || e.ScopeHash != m.ScopeHash || !e.WithinLimit(timeout) || !e.ReusableIn(noInfection) {
			return nil, false
		}
		st, ok := statusFromString(e.Status)
		if !ok {
			return nil, false
		}
		results[i] = MutantResult{
			Mutant: m, Status: st, Tests: e.Tests, AllTests: e.AllTests, KilledBy: e.KilledBy,
			Reason: e.Reason, Reused: true, testHashes: e.TestHashes, limit: e.Limit, defaultLimit: e.DefaultLimit,
			Narrowed: e.Narrowed, Uninfected: e.Uninfected, noInfection: e.NoInfection, together: e.Together,
		}
	}
	return results, true
}

// runEnv は、Run の中でパッケージをまたいで使うものです。
type runEnv struct {
	cfg      Config
	dir, tmp string
	rep      *Report
	b        *builder
	tc       toolchain
	patterns []string // 読み込みに使ったパターン(Config.Patterns。空なら ./...)
}

// measure は、テスト元 s のカバレッジ用のバイナリをビルドし、テストを 1 つずつ実行してカバレッジを測ります。
// 1 回の Run で 1 回だけです。ビルドか、テストの一覧の取得が失敗したら(go かテストバイナリが 0 でない終了コードで
// 終わった)、s.covErr と s.covWarning に覚え、次からは試さずに同じエラーを返します。取り消されたときと、
// 起動できなかったときは、覚えずにエラーを返します(baseline と同じ。失敗と取り違えてテスト元を外さないため)。
func (e *runEnv) measure(ctx context.Context, s *testSource) error {
	if s.cov != nil {
		return nil
	}
	if s.covErr != nil {
		return s.covErr
	}
	failed := func(err error, stage string) error {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && ctx.Err() == nil {
			s.covErr = err
			s.covWarning = coverFailureWarning(s.path, stage)
		}
		return err
	}
	covBin := s.binPath(e.tmp, "cover.")
	e.rep.CoverBuilds++
	limit := cmp.Or(e.cfg.coverPkgLimit, maxCoverPkg)
	if err := e.tc.buildCover(ctx, e.dir, s.path, coverPkgs(s.links, e.patterns, limit), covBin); err != nil {
		return failed(err, "カバレッジ用のビルド")
	}
	cov, err := e.tc.measure(ctx, covBin, s.dir, filepath.Join(e.tmp, "cover", strconv.Itoa(s.index)), e.cfg.Parallel)
	if err != nil {
		// テストを 1 つずつ実行して落ちたものは Failed に入り、エラーにはならない。0 でない終了コードのエラーは、
		// テストの一覧の取得(-test.list)の失敗だけ。
		return failed(fmt.Errorf("%s: %w", s.path, err), "テストの一覧の取得")
	}
	s.cov = cov
	if len(cov.Failed) > 0 {
		s.warning = isolatedFailureWarning(s.path, cov.Failed, e.cfg.CrossPackage)
	}
	return nil
}

// baseline は、テスト元 s の切り替え用のバイナリ(ビルドしておく)で、変異なしで全テストを 1 回実行します。
// 1 回の Run で 1 回だけです。テストが落ちたら(テストバイナリが 0 でない終了コードで終わった)s.baselineErr と
// s.baselineWarning に覚え、次からは試さずに同じエラーを返します。取り消されたときと、テストバイナリを起動できな
// かったときは、覚えずにエラーを返します(テストが落ちたと取り違えて、テスト元を外した結果を保存しないため)。
func (e *runEnv) baseline(ctx context.Context, s *testSource) error {
	if s.baselined {
		return nil
	}
	if s.baselineErr != nil {
		return s.baselineErr
	}
	took, err := e.runBaseline(ctx, s, nil)
	if err != nil {
		return err
	}
	s.took, s.baselined = took, true
	return nil
}

// baselineTests は、ほかのパッケージの判定に使うテスト元 s で、束 batch(results の添字)のミュータントが使うテストが
// 変異なしで通ることを確かめ、s を使えないミュータントの添字を返します。全テストの実行(baseline)が済んでいれば
// 何もしません。
//
//  1. 束で使うテストの和集合を、一緒に変異なしで実行します(-test.run)。それが s の全テストになるときと、正規表現が
//     長すぎるときは、全テストの実行(baseline)にします。前に一緒に通った組が和集合を含むなら、実行しません。
//  2. 和集合が落ちたら、ミュータントごとに、そのミュータントが使うテストの組を一緒に実行して確かめ直し、落ちる組を
//     使うミュータントだけを返します(組ごとに 1 回の Run で 1 回)。
//
// 全テストでなく、使うテストだけを実行するのは、ほかのパッケージの判定では、--since で 1 個を数本のテストで判定する
// ために、重いテスト元(runner なら 30 秒近い)の全テストを実行していたためです。束をまたいで「通ったテスト」を貯めて
// 足りない分だけを実行すると、一緒に実行したことのない組でミュータントを実行し、順に依存するテストが変異と関係なく
// 落ちて Killed になります。和集合が落ちたときにミュータントごとに確かめ直すのは、同じ
// ミュータントの判定が、一緒に判定するミュータント(束の中身)で変わらないようにするためです(変わると、キャッシュ
// ありと --no-cache で判定が食い違う)。和集合が通れば、その部分の組も通るとみなします(全テストが通ればどの部分も
// 通るとみなす、自分のテスト元の変異なしの実行と同じ近似)。上限の下限は、全テストを実行していないときは、測った
// テストごとの時間の合計を使います(defaultLimit)。
//
// 落ちた組の最初の失敗したテストは、s.baselineWarning に入れます(警告)。取り消しと起動の失敗はエラーで返します。
func (e *runEnv) baselineTests(ctx context.Context, s *testSource, results []MutantResult, batch []int) ([]int, error) {
	if s.baselined {
		return nil, nil
	}
	setOf := func(i int) []string {
		u := results[i].unit(s)
		if u.runsAll() {
			return s.cov.Tests
		}
		return u.tests
	}
	var union []string
	seen := map[string]bool{}
	for _, i := range batch {
		for _, t := range setOf(i) {
			if !seen[t] {
				seen[t] = true
				union = append(union, t)
			}
		}
	}
	ok, err := e.checkSet(ctx, s, union)
	if err != nil || ok {
		return nil, err
	}
	var bad []int
	for _, i := range batch {
		ok, err := e.checkSet(ctx, s, setOf(i))
		if err != nil {
			return nil, err
		}
		if !ok {
			bad = append(bad, i)
		}
	}
	return bad, nil
}

// checkSet は、テスト元 s のテスト tests を一緒に変異なしで実行して通るかを返します。結果は s に覚えます。
// tests が全テストになるときと、正規表現が長すぎるときは全テストの実行(baseline)です。
func (e *runEnv) checkSet(ctx context.Context, s *testSource, tests []string) (bool, error) {
	if len(tests) == 0 || s.baselined {
		return true, nil
	}
	set := map[string]bool{}
	for _, t := range tests {
		set[t] = true
	}
	for _, run := range s.passedRuns {
		if containsAll(run, set) {
			return true, nil
		}
	}
	pattern := coverage.RunPattern(slices.Sorted(maps.Keys(set)))
	if len(set) >= len(s.cov.Tests) || len(pattern) > maxRunPattern {
		if s.baselineErr != nil {
			return false, nil
		}
		err := e.baseline(ctx, s)
		if err != nil && s.baselineErr == nil {
			return false, err // 取り消しか、起動の失敗
		}
		return err == nil, nil
	}
	key := pattern
	if _, failed := s.failedSets[key]; failed {
		return false, nil
	}
	_, err := e.tc.baseline(ctx, s.bin, s.dir, []string{"-test.run=" + pattern})
	var exitErr *exec.ExitError
	if errors.Is(err, errBaselineFailed) && errors.As(err, &exitErr) && ctx.Err() == nil {
		fw := &failWatcher{}
		fmt.Fprintln(fw, err.Error())
		if s.failedSets == nil {
			s.failedSets = map[string]string{}
		}
		s.failedSets[key] = fw.name()
		if s.baselineWarning == "" {
			s.baselineWarning = baselineFailureWarning(s.path, fw.name())
		}
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%s: %w", s.path, err)
	}
	s.passedRuns = append(s.passedRuns, set)
	return true, nil
}

func containsAll(run, set map[string]bool) bool {
	for t := range set {
		if !run[t] {
			return false
		}
	}
	return true
}

// runBaseline は、変異なしの実行を 1 回します。テストが落ちたら s.baselineErr と s.baselineWarning に覚えます
// (取り消しと起動の失敗は覚えない。baseline を見てください)。
func (e *runEnv) runBaseline(ctx context.Context, s *testSource, args []string) (time.Duration, error) {
	took, err := e.tc.baseline(ctx, s.bin, s.dir, args)
	var exitErr *exec.ExitError
	if errors.Is(err, errBaselineFailed) && errors.As(err, &exitErr) && ctx.Err() == nil {
		fw := &failWatcher{}
		fmt.Fprintln(fw, err.Error())
		s.baselineErr = fmt.Errorf("%s: %w", s.path, err)
		s.baselineWarning = baselineFailureWarning(s.path, fw.name())
		return 0, s.baselineErr
	}
	if err != nil {
		return 0, fmt.Errorf("%s: %w", s.path, err)
	}
	return took, nil
}

// pkgRun は、前回と違うパッケージ 1 つを判定します(2 段目)。
type pkgRun struct {
	env *runEnv
	p   *instrument.Package
	// sources は、このパッケージのミュータントの判定に使うテスト元です。パッケージ自身を先にし、残りは
	// インポートパスの順です(Config.CrossPackage でなければ、パッケージ自身だけ)。
	sources    []*testSource
	mutants    []instrument.Mutant
	prev       *cache.Package    // 前回の結果。なければ nil
	testHashes map[string]string // 今回のテストのハッシュ(Tests と同じ形で引く)。キャッシュを使わないなら nil
	// dropped は、変異なしで落ちたテスト元を、このパッケージの判定から外したことを表します(run が埋める)。
	dropped bool
}

// run はカバレッジを測り、前回の結果を使えないミュータントだけを実行します。
// パッケージ自身の切り替え用のバイナリは、前回の記録がなければ(実行するミュータントがほぼ必ずある)カバレッジの
// 測定と同時にビルドし、記録があれば実行するミュータントがあるときだけビルドします。
//
// 実行は、テスト元を pr.sources の順に 1 つずつ処理します。テスト元 s では、まだ検出されていない(Killed でも
// Timeout でもない)ミュータントのうち、s に通るテストがあるものだけを集め、s のバイナリをビルドして(1 回の Run で
// 1 回)、変異なしで全テストを実行し、並べて実行します。1 つもなければ s のバイナリはビルドしません。すべての
// テスト元のあとで残ったものは Survived です。builder は並列に使えないので、ビルドはテスト元のあいだにだけ入ります。
//
// ほかのパッケージのテスト元 s で変異なしの全テストが失敗したら、止めずに警告を出し、s をこのパッケージの判定に
// 使いません。集めたミュータントの Tests とテストのハッシュから s のテストを除き(除かないと、s が直ったあとも、
// 実行していないテストで判定した記録を使い回す)、ほかに実行するテスト元がなければ NoCoverage にします。
// s のカバレッジ用のビルドか測定が失敗したときも、同じく警告を出して、s を初めから使いません。
// s がこのパッケージなら、どちらもエラーで止めます。外したときは、記録にこのパッケージのハッシュを付けません
// (pr.dropped。saveSnapshot)。
func (pr *pkgRun) run(ctx context.Context) ([]MutantResult, []string, error) {
	p, e := pr.p, pr.env
	results := make([]MutantResult, len(pr.mutants))
	if len(pr.sources) == 0 {
		// このパッケージを判定に使うテストがないので、どのミュータントにも通るテストがない。
		for i, m := range pr.mutants {
			results[i] = MutantResult{Mutant: m, Status: NoCoverage}
		}
		return results, nil, nil
	}
	// 実行するミュータントは、先回りしないときと同じく、このビルドの前に外してあった場所で決める
	// (このビルドが場所を外したあとで失敗したら、エラーにするため)。
	excludedBeforeBuild := maps.Clone(e.b.excluded)
	var own *testSource
	if s := pr.sources[0]; s.path == p.PkgPath {
		own = s
	}
	var early *job[struct{}]
	var earlyErr error
	if pr.prev == nil && own != nil && own.bin == "" {
		bin := own.binPath(e.tmp, "")
		// 終わるまで builder にはこの仕事だけが触る。
		early = start(ctx, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, e.b.build(ctx, own.path, bin)
		})
		// Windows では、動いている go が一時ディレクトリの片付けを邪魔するので、終わるのを待ってから戻る。
		defer early.stop()
	}
	var warnings []string
	var sources []*testSource // カバレッジを測れたテスト元(pr.sources の順)
	measure := func(ss []*testSource) error {
		for _, s := range ss {
			if err := e.measure(ctx, s); err != nil {
				if s.covErr == nil || s == own {
					return err
				}
				warnings = append(warnings, s.covWarning)
				pr.dropped = true
				continue
			}
			sources = append(sources, s)
			if s.warning != "" {
				warnings = append(warnings, s.warning)
			}
		}
		return nil
	}
	// 速い範囲(Config.CrossUncovered)では、自分のテストが通るミュータントは、フラグなしと同じく自分のテストだけで
	// 判定する(byOwn)。ほかのテスト元のカバレッジは、自分のテストが通らないミュータントがあるときだけ測る。
	rest := pr.sources
	byOwn := make([]*MutantResult, len(pr.mutants))
	needRest := !e.cfg.CrossUncovered || own == nil
	if own != nil {
		if err := measure(pr.sources[:1]); err != nil {
			return nil, nil, err
		}
		rest = pr.sources[1:]
		for i, m := range pr.mutants {
			if _, ex := excludedBeforeBuild[m.Site]; ex || !e.cfg.CrossUncovered {
				continue
			}
			if r := selectTests(m, []*testSource{own}); r.Status != NoCoverage {
				byOwn[i] = &r
			} else {
				needRest = true
			}
		}
	}
	if needRest {
		if err := measure(rest); err != nil {
			return nil, nil, err
		}
	}
	if early != nil {
		if _, earlyErr = early.wait(); earlyErr == nil {
			own.bin = own.binPath(e.tmp, "")
		}
	}

	var toRun []int
	for i, m := range pr.mutants {
		if reason, ok := excludedBeforeBuild[m.Site]; ok {
			results[i] = MutantResult{Mutant: m, Status: CompileError, Reason: reason}
			continue
		}
		var r MutantResult
		if byOwn[i] != nil {
			r = *byOwn[i]
		} else {
			r = selectTests(m, sources)
		}
		if r.Status == NoCoverage {
			results[i] = r
			continue
		}
		r.testHashes = subset(pr.testHashes, r.Tests)
		// together は、選んだテスト元のどれかに単独で落ちるテストがあること(そのテスト元では全テストを一緒に実行
		// する)と、あとで、単独の確かめでも落ちるテストのために一緒に実行したことです(あとで足す。Killed は、検出した
		// テスト元のものだけにする)。変異なしで落ちて外したテスト元も入れる(次の回も同じテスト元を選ぶので、記録と
		// 今回が同じ形かを、選んだ時点で比べられる)。
		r.together = isolatedFailures(r.units)
		if pr.prev != nil {
			// 一緒に実行して出した判定(Together)は、今回も単独で落ちるテストのあるテスト元で判定するときだけ使い、
			// 単独で出した判定は、そうでないときだけ使う(Killed の意味が違うため)。単独の確かめでも落ちるテストで
			// 一緒に実行した判定は、今回それがわからないので使わずにやり直すことがある(実行しすぎるだけ)。
			if ent, ok := pr.prev.Mutants[m.Key]; ok && ent.ReusableIn(e.cfg.NoInfection) && ent.Together == togetherFor(&r, ent) &&
				ent.Reusable(m.ScopeHash, r.Tests, r.AllTests, pr.testHashes, e.cfg.Timeout) {
				if st, ok := statusFromString(ent.Status); ok {
					r.Status, r.KilledBy, r.Reused = st, ent.KilledBy, true
					r.limit, r.defaultLimit = ent.Limit, ent.DefaultLimit
					r.Narrowed, r.Uninfected, r.noInfection, r.together = ent.Narrowed, ent.Uninfected, ent.NoInfection, ent.Together
					results[i] = r
					continue
				}
			}
		}
		results[i] = r
		toRun = append(toRun, i)
	}
	if len(toRun) == 0 {
		// 先回りのビルドは使わないので、失敗していても捨てる。
		return results, warnings, nil
	}

	// ビルドで外れた変異の場所のミュータントは実行しない(最後に CompileError にする)。
	excluded := func(i int) bool {
		_, ex := e.b.excluded[results[i].Site]
		return ex
	}
	// pending は toRun と配列を分ける(slices.DeleteFunc が詰めて末尾を 0 にするので、共有すると、最後に toRun を
	// 見るときに添字 0 のミュータントを触る)。
	pending := slices.Clone(toRun)
	for _, i := range pending {
		results[i].Status = Survived
	}
	// ran は、どこかのテスト元で実行したミュータント、narrowed は、どこかのテスト元で記録で絞ってテストを
	// 省いたミュータントです(最後に印を決める)。
	ran, narrowed := map[int]bool{}, map[int]bool{}
	for _, s := range sources {
		var batch []int
		for _, i := range pending {
			if results[i].unit(s) != nil {
				batch = append(batch, i)
			}
		}
		if len(batch) == 0 {
			continue
		}
		if s.bin == "" {
			if s == own && earlyErr != nil {
				return nil, nil, earlyErr
			}
			bin := s.binPath(e.tmp, "")
			if err := e.b.build(ctx, s.path, bin); err != nil {
				return nil, nil, err
			}
			s.bin = bin
		}
		batch = slices.DeleteFunc(batch, excluded)
		// drop は、ほかのテスト元 s で、一緒に実行する組が変異なしで落ちるミュータントから、s の単位を外します。
		drop := func(bad []int) {
			if len(bad) == 0 {
				return
			}
			warnings = append(warnings, s.baselineWarning)
			pr.dropped = true
			for _, i := range bad {
				r := &results[i]
				r.useUnits(slices.DeleteFunc(slices.Clone(r.units), func(u runUnit) bool { return u.src == s }))
				r.testHashes = subset(pr.testHashes, r.Tests)
			}
			batch = slices.DeleteFunc(batch, func(i int) bool { return slices.Contains(bad, i) })
		}
		// 変異なしの実行。自分のテスト元は全テストで、落ちたら止める。ほかのテスト元で、単独で落ちるテストがあるもの
		// (全テストを一緒に実行する)は、使うテストを一緒に実行して、落ちる組を使うミュータントからは s を外す。単独で
		// 実行するテスト元では、単独で通ることを、記録と単独の確かめで裏付ける(下)。
		if s == own {
			if err := e.baseline(ctx, s); err != nil {
				return nil, nil, err
			}
		} else if len(s.cov.Failed) > 0 {
			bad, err := e.baselineTests(ctx, s, results, batch)
			if err != nil {
				return nil, nil, err
			}
			drop(bad)
		}
		if len(batch) == 0 {
			pending = slices.DeleteFunc(pending, func(i int) bool { return excluded(i) || results[i].Status != Survived })
			continue
		}
		// 感染で選ぶ: 記録し、記録が取れなかったテスト(--no-infection ではすべて)を変異なしで単独に確かめ、
		// ミュータントごとに実行するテストを決める。上限は下で、外す前の単位で決める。
		if !e.cfg.NoInfection {
			if err := e.record(ctx, s, results, batch); err != nil {
				return nil, nil, err
			}
		}
		if err := e.checkAlone(ctx, s, results, batch); err != nil {
			return nil, nil, err
		}
		var together []int
		batch = slices.DeleteFunc(batch, func(i int) bool {
			plan(s, &results[i], e.cfg.NoInfection)
			u := results[i].unit(s)
			if u.together {
				together = append(together, i)
				if len(s.cov.Failed) == 0 && !slices.Contains(warnings, s.aloneWarning) {
					// 単独の確かめでも落ちたテストを使うので、一緒に実行する(Killed の意味が変わるので知らせる)。
					warnings = append(warnings, s.aloneWarning)
				}
				return false
			}
			if len(u.pick) == 0 {
				narrowed[i] = true
				return true
			}
			return false
		})
		// ほかのテスト元で、単独の確かめでも落ちるテストを使う単位は、全テストを一緒に実行するので、全テストが
		// 変異なしで通るかを確かめる(単独で落ちるテストのあるテスト元は、上で確かめてある。自分のテスト元は全テストの
		// 実行が通っている)。
		if s != own && len(s.cov.Failed) == 0 && len(together) > 0 {
			bad, err := e.baselineTests(ctx, s, results, together)
			if err != nil {
				return nil, nil, err
			}
			drop(bad)
		}
		// 上限は、外す前の単位で決める(一緒に実行する単位は全テスト)。テスト 1 本ずつの起動にも、この値を使う。
		for _, i := range batch {
			r := &results[i]
			r.defaultLimit = defaultLimit(s, r.unit(s), s == own)
			r.limit = cmp.Or(e.cfg.Timeout, r.defaultLimit)
		}
		n, err := runMutants(ctx, e.tc, s, results, batch, e.cfg.Parallel)
		if err != nil {
			return nil, nil, err
		}
		e.rep.TestRuns += n
		for _, i := range batch {
			if r := &results[i]; r.Status == Killed {
				r.together = r.unit(s).together // 検出したテスト元の実行の形
			} else {
				r.together = r.together || r.unit(s).together
			}
			ran[i] = true
			narrowed[i] = narrowed[i] || results[i].unit(s).picked
		}
		pending = slices.DeleteFunc(pending, func(i int) bool { return excluded(i) || results[i].Status != Survived })
	}
	// 印: Narrowed は、どの判定でも、通るテストの一部を感染しなかったので実行しなかったこと(--no-infection では
	// 使い回さない)。Uninfected は、Survived で、1 回も実行しなかったこと。
	for _, i := range toRun {
		if r := &results[i]; !excluded(i) && r.Status != NoCoverage {
			r.noInfection = e.cfg.NoInfection
			r.Narrowed = narrowed[i]
			r.Uninfected = r.Status == Survived && narrowed[i] && !ran[i]
		}
	}
	return results, warnings, nil
}

// isolatedFailures は、units のどれかのテスト元に、単独で落ちるテストがあるか(全テストを一緒に実行して判定する
// テスト元か)を返します。
func isolatedFailures(units []runUnit) bool {
	return slices.ContainsFunc(units, func(u runUnit) bool { return len(u.src.cov.Failed) > 0 })
}

// togetherFor は、前回の記録 ent を使い回すために、記録の Together と一致すべき今回の値を返します。検出した
// テストのわかる Killed は、そのテストのテスト元に単独で落ちるテストがあるか(検出の意味は、そのテスト元の実行の
// 形だけで決まる)、それ以外は、選んだテスト元のどれかにあるか(r.together)です。
func togetherFor(r *MutantResult, ent cache.Entry) bool {
	if ent.Status != Killed.String() || ent.KilledBy == "" {
		return r.together
	}
	path := r.PkgPath
	if i := strings.LastIndex(ent.KilledBy, "."); i >= 0 {
		path = ent.KilledBy[:i] // ほかのテスト元のテストは「パッケージパス.テスト名」(テスト名にドットはない)
	}
	return isolatedFailures(slices.DeleteFunc(slices.Clone(r.units), func(u runUnit) bool { return u.src.path != path }))
}

// defaultLimit は、テスト元 s での単位 u の実行 1 回の既定の上限です。s.took は s の変異なしの全テストを 1 本だけ
// 実行した時間です。s.cov.Durations はミュータントの実行と同じ数を同時に動かして測るので、並列の負荷による
// 遅れが入ります。
//
// 全テストの変異なしの実行をしていないテスト元(ほかのパッケージの判定で、使うテストだけを確かめたもの。
// baselineTests)では、s.took の代わりに、測った全テストの時間の合計を下限にします。1 つずつ別のプロセスで、
// 並列の負荷の下で測った時間の合計なので、全テストを 1 本だけ実行した時間より長いとみなします(上限を、全テストを
// 実行したときより短くしないため。短くすると、終わるはずのミュータントが Timeout になり、スコアが黙って上がる)。
//
// 下限に s.took を使うのは、判定するミュータントのパッケージ自身のテスト元(own。全テストの変異なしの実行を、
// 上限を決める前に必ずしている)だけです。ほかのテスト元では、全テストの実行をしたかどうかが、Run の組み立て
// (先に処理したパッケージ、--since、一緒に実行する単位があったか)で変わるので、いつも測った全テストの時間の
// 合計を使います(同じミュータントの上限を、一緒に判定するミュータントで変えないため)。
func defaultLimit(s *testSource, u *runUnit, own bool) time.Duration {
	tests := u.tests
	if u.runsAll() {
		tests = s.cov.Tests
	}
	var sum time.Duration
	for _, t := range tests {
		sum += s.cov.Durations[t]
	}
	floor := s.took
	if !own {
		floor = 0
		for _, t := range s.cov.Tests {
			floor += s.cov.Durations[t]
		}
	}
	return 3*max(floor, sum) + 5*time.Second
}

func subset(m map[string]string, keys []string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		if h, ok := m[k]; ok {
			out[k] = h
		}
	}
	return out
}

// saveSnapshot は、今回結果を出したパッケージの記録を snap に入れます。
// 今回対象にしなかったパッケージの記録は残します。
//
// unstamped にあるパッケージ(変異なしで落ちたテスト元を外して判定した)の記録には、今回のパッケージのハッシュを
// 付けません。テスト元が落ちたのは、ファイルの変更でなく環境のせいかもしれず、直ったあとにファイルが同じだからと
// 1 段目で使い回すと、外したまま判定した結果が残るためです。2 段目では、テスト元が直れば通るテストの集合が
// 変わるので、実行し直します。
//
// partial にあるパッケージ(--since で一部のミュータントしか判定していない)は、前回の記録に
// キーごとに併合します。判定しなかったミュータントの記録は、前のパッケージのハッシュのまま残るので、
// それらを含む次の実行は 1 段目に入らず、2 段目の条件で確かめ直します。
func saveSnapshot(snap *cache.Snapshot, results []MutantResult, warnings map[string][]string, fps map[string]string, partial, unstamped map[string]bool) {
	byPkg := map[string]map[string]cache.Entry{}
	for _, r := range results {
		if byPkg[r.PkgPath] == nil {
			byPkg[r.PkgPath] = map[string]cache.Entry{}
		}
		e := cache.Entry{
			// 今回判定した結果も、今回確かめ直して使い回した結果も、今回のハッシュで判定済みとする。
			Fingerprint: fps[r.PkgPath],
			ScopeHash:   r.ScopeHash,
			Status:      r.Status.String(),
			Tests:       r.Tests,
			AllTests:    r.AllTests,
			KilledBy:    r.KilledBy,
			TestHashes:  r.testHashes,
			Reason:      r.Reason,
			Narrowed:    r.Narrowed,
			Uninfected:  r.Uninfected,
			NoInfection: r.noInfection && r.Status == Survived,
			Together:    r.together,
		}
		if r.Status == Timeout {
			// 使い回した Timeout も、前の記録の上限を引き継ぐ(0 にすると、次の実行で上限を比べられない)。
			e.Limit, e.DefaultLimit = r.limit, r.defaultLimit
		}
		if unstamped[r.PkgPath] {
			e.Fingerprint = ""
		}
		byPkg[r.PkgPath][r.Key] = e
	}
	for pkg, entries := range byPkg {
		if partial[pkg] {
			merged := map[string]cache.Entry{}
			if prev := snap.Packages[pkg]; prev != nil {
				for k, e := range prev.Mutants {
					merged[k] = e
				}
			}
			for k, e := range entries {
				merged[k] = e
			}
			snap.Packages[pkg] = &cache.Package{Mutants: merged, Warnings: warnings[pkg]}
			continue
		}
		snap.Packages[pkg] = &cache.Package{Mutants: entries, Warnings: warnings[pkg]}
	}
}
