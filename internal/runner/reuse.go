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
		// テストファイルは、go list の結果があれば、今のビルドの設定で使うものだけを読む(ビルド制約で外れる
		// ファイルの同じ名前のテストに、使うほうのハッシュを上書きさせない)。なければディレクトリで見る。
		var files []string
		if lp, ok := deps.local[p.PkgPath]; ok {
			files = lp.testFiles()
		}
		th, all, err := cache.TestHashes(p.Dir, files, identity.Hash(lang, deps.tests[p.PkgPath]))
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
			th, all, err := cache.TestHashes(s.dir, lp.testFiles(), identity.Hash("go "+s.goVersion, deps.tests[s.path]))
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
		s.warnings = append(s.warnings, isolatedFailureWarning(s.path, cov.Failed, e.cfg.CrossPackage))
	}
	for _, t := range cov.Retried {
		s.warnings = append(s.warnings, coverRetryWarning(s.path, t))
	}
	return nil
}

// baseline は、テスト元 s の切り替え用のバイナリ(ビルドしておく)で、変異なしで全テストを 1 回実行します。
// 1 回の Run で 1 回だけです。テストが落ちたら(テストバイナリが 0 でない終了コードで終わった)s.baselineErr と
// s.baselineWarning に覚え、次からは試さずに同じエラーを返します。取り消されたときと、テストバイナリを起動できな
// かったときは、覚えずにエラーを返します(テストが落ちたと取り違えて、テスト元を外した結果を保存しないため)。
// 落ちたときは、map の range の包みのせいでないかを確かめます(unwrapMapRanges)。
func (e *runEnv) baseline(ctx context.Context, s *testSource) error {
	if s.baselined {
		return nil
	}
	if s.baselineErr != nil {
		return s.baselineErr
	}
	took, err := e.runBaseline(ctx, s, nil)
	if err != nil && s.baselineErr != nil {
		took, err = e.unwrapMapRanges(ctx, s, err)
	}
	if err != nil {
		return err
	}
	s.took, s.baselined = took, true
	return nil
}

// unwrapMapRanges は、テスト元 s の変異なしの実行が落ちたとき(failed)、map の range の包み(記録で map の順を変える
// ためのもの)のせいかを確かめます。s のパッケージの包みを外して s のバイナリをビルドし直し、もう一度実行します。
// それでも落ちたら、どのパッケージの包みも外して、もう一度だけ試します(s のバイナリは、s がリンクするほかの
// パッケージの包みも含む)。外す包みがなくても、s のバイナリが、ほかのテスト元のために包みを外す前のビルドなら
// (s.mapDrops)、いまの overlay でビルドし直して試します。
//
// 外して通ったら、包んだもとのバイナリでもう 1 回実行し、また落ちたときだけ包みのせいとみなして、外したまま警告を
// 残します。もとのバイナリでも通ったら、包みと関係のない揺れなので、包みとバイナリを戻し、最初の実行のとおり変異なしで
// 落ちたとして、そのエラーを返します(包みのないパッケージと同じ)。外す包みがないか、外しても落ちたら、落ちた実行のエラーを返します(s.baselineErr と
// s.baselineWarning は、最後の実行のもの)。外しても落ちたときは、包みのせいではないので、外した包みと s のバイナリを
// 戻します(あとでビルドするパッケージの包みを、黙って消したままにしないため)。
//
// 取り消し、テストバイナリの起動の失敗、overlay の書き出しやビルドの失敗では、包みとバイナリを戻し、s.baselineErr と
// s.baselineWarning を消してエラーを返します(テストが落ちたと覚えると、baselineTests が
// テスト元を外した結果を出す)。包みは、AllocsPerRun のように割り当てを数えるテストや、呼び出し元の関数の名前を
// 見るテスト(包んだ range の本体は関数になる)を変えることがあります。
func (e *runEnv) unwrapMapRanges(ctx context.Context, s *testSource, failed error) (time.Duration, error) {
	if e.b == nil || e.b.in == nil {
		return 0, failed
	}
	orig, origDrops := s.bin, s.mapDrops
	first, firstErr, firstWarning := failed, s.baselineErr, s.baselineWarning
	var restores []func()
	undo := func() error {
		s.bin, s.mapDrops = orig, origDrops
		if len(restores) == 0 {
			return nil
		}
		for _, r := range restores {
			r()
		}
		restores = nil
		return e.b.regenerate()
	}
	abort := func(err error) (time.Duration, error) {
		err = errors.Join(err, undo())
		s.baselineErr, s.baselineWarning = nil, ""
		return 0, err
	}
	for i, pkg := range []string{s.path, ""} {
		restore := e.b.in.DropMapRanges(pkg)
		if restore != nil {
			restores = append(restores, restore)
			if err := e.b.regenerate(); err != nil {
				return abort(err)
			}
		} else if pkg != "" || s.mapDrops == e.b.mapDrops {
			continue
		}
		bin := s.binPath(e.tmp, "nomap"+strconv.Itoa(i))
		if err := e.b.build(ctx, s.path, bin); err != nil {
			return abort(err)
		}
		s.bin, s.baselineErr, s.baselineWarning = bin, nil, ""
		took, err := e.runBaseline(ctx, s, nil)
		if err != nil {
			if s.baselineErr == nil {
				return abort(err) // 取り消しか、起動の失敗
			}
			failed = err
			continue
		}
		// 揺れでないかを、包んだもとのバイナリで確かめる。
		s.bin = orig
		if _, err := e.runBaseline(ctx, s, nil); err == nil {
			// 包んでも通ったので、包みのせいではなく揺れ。包みとバイナリを戻し、最初の実行のとおり変異なしで落ちたと
			// 扱う(包みのないパッケージと同じ。揺れを黙って通さず、包みのせいとも取り違えない)。
			if err := undo(); err != nil {
				return abort(err)
			}
			s.baselineErr, s.baselineWarning = firstErr, firstWarning
			return 0, first
		} else if s.baselineErr == nil {
			return abort(err)
		}
		// 包んだバイナリでの記録と単独の確かめは、包みのせいで落ちたかもしれないので捨てる(使うときに記録し直す)。
		s.bin, s.baselineErr, s.baselineWarning, s.rec, s.alone, s.aloneTook = bin, nil, "", nil, nil, nil
		if restore != nil {
			e.b.mapDrops++
		}
		s.mapDrops = e.b.mapDrops
		e.b.mapWarnings = append(e.b.mapWarnings, mapRangeBaselineWarning(s.path, pkg))
		return took, nil
	}
	if err := undo(); err != nil {
		return abort(err)
	}
	return 0, failed
}

// mapRangeBaselineWarning は、変異なしの実行が map の range を包んだときだけ落ちたので、包みを外したときの警告です。
// pkg は外したパッケージです(空なら全部)。
func mapRangeBaselineWarning(source, pkg string) string {
	what := pkg + " の map の range を"
	if pkg == "" {
		what = "どのパッケージの map の range も"
	}
	return fmt.Sprintf("%s のテストは、map の range を包むと変異なしの実行で落ちたので、%s包まずにビルドし直しました"+
		"(感染の記録で map の順を変える回は、そこでは自然の順と同じになります)", source, what)
}

// baselineTests は、ほかのパッケージの判定に使うテスト元 s で、全テストを一緒に実行する単位(単独で落ちるテストの
// あるテスト元と、単独の確かめでも落ちたテストを使う単位)を使う束 batch(results の添字)のために、s の全テストを
// 変異なしで一緒に実行し(baseline。1 回の Run で 1 回)、落ちたら batch の全部を、s を使えないミュータントとして
// 返します。全テストの実行が済んでいれば何もしません。
//
// 単独で実行する単位は、記録と単独の確かめで単独で通ることを裏付けるので、ここでは扱いません(全テストを変異なしで
// 一緒に実行するのは、一緒に実行して判定する単位の裏付けだけ)。前は、束で使うテストの和集合と、ミュータントごとの
// 組を一部だけ実行していましたが、判定もテストを単独で実行する形にしてからは、呼ぶのは全テストの単位だけで、一部の組の
// 道は通らなくなったので消しました(2026-12-07)。
//
// 落ちたときの最初の失敗したテストは、s.baselineWarning に入れます(警告)。取り消しと起動の失敗はエラーで返します。
func (e *runEnv) baselineTests(ctx context.Context, s *testSource, batch []int) ([]int, error) {
	if s.baselined || len(batch) == 0 {
		return nil, nil
	}
	if err := e.baseline(ctx, s); err != nil {
		if s.baselineErr == nil {
			return nil, err // 取り消しか、起動の失敗
		}
		return slices.Clone(batch), nil
	}
	return nil, nil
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
// 1 回)、記録と単独の確かめで実行するテストを決め、ミュータントを並べて実行します。1 つもなければ s のバイナリは
// ビルドしません。すべてのテスト元のあとで残ったものは Survived です。builder は並列に使えないので、ビルドはテスト元の
// あいだにだけ入ります。
//
// 変異なしで全テストを実行するのは、自分のテスト元(s がこのパッケージ)と、ほかのテスト元のうち、全テストを一緒に
// 実行する単位(単独で落ちるテストのあるテスト元と、単独の確かめでも落ちたテストを使う単位)があるときだけです。
// 単独で実行するテストは、記録と単独の確かめで、単独で通ることを裏付けます。ほかのパッケージのテスト元 s で、
// その全テストの実行が失敗したら、止めずに警告を出し、一緒に実行する単位を使うミュータントの判定に s を使いません。
// 集めたミュータントの Tests とテストのハッシュから s のテストを除き(除かないと、s が直ったあとも、実行していない
// テストで判定した記録を使い回す)、ほかに実行するテスト元がなければ NoCoverage にします。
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
			warnings = append(warnings, s.warnings...)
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
			own.bin, own.mapDrops = own.binPath(e.tmp, ""), e.b.mapDrops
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
					warnings = appendNew(warnings, retryWarnings(slices.Concat(pr.prev.Warnings, pr.prev.Kept), r.units)...)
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
	// ranTogether は、どこかのテスト元で、全テストを一緒に実行する単位で実行したミュータントです(印 together)。
	ran, narrowed, ranTogether := map[int]bool{}, map[int]bool{}, map[int]bool{}
	// planned は、どこかのテスト元で実行するテストを決めたミュータント、infected は、そのうち、記録で感染したテスト
	// (か、記録で決められないテスト)がある単位があったミュータントです(Uninfected の印)。
	planned, infected := map[int]bool{}, map[int]bool{}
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
			s.bin, s.mapDrops = bin, e.b.mapDrops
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
				// 外したテスト元では一緒に実行しないので、残った単位と、実行した形から決め直す(外したテスト元のために、
				// 一緒に実行していない判定に印を残さない)。
				r.together = isolatedFailures(r.units) || ranTogether[i]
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
			bad, err := e.baselineTests(ctx, s, batch)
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
		for {
			if !e.cfg.NoInfection {
				if err := e.record(ctx, s, results, batch); err != nil {
					return nil, nil, err
				}
			}
			if err := e.checkAlone(ctx, s, results, batch); err != nil {
				return nil, nil, err
			}
			// ほかのテスト元で、単独で通ることを裏付けられないテストがあれば、それを使う単位は全テストを一緒に実行する
			// ので、実行するテストを決める前に、全テストを変異なしで実行する(下の baselineTests と同じ 1 回)。その実行が
			// map の range の包みのせいで落ちて、包みを外してビルドし直したら(unwrapMapRanges が s.rec と s.alone を
			// 捨てる)、外したバイナリで記録と単独の確かめをやり直す。包んだバイナリの結果で決めると、単独でも落ちると
			// 取り違えて一緒に実行する。
			if s == own || len(s.cov.Failed) > 0 || s.baselined || s.baselineErr != nil || !failsAlone(s, results, batch) {
				break
			}
			bin := s.bin
			if err := e.baseline(ctx, s); err != nil && s.baselineErr == nil {
				return nil, nil, err // 取り消しか、起動の失敗
			}
			if s.bin == bin {
				break
			}
		}
		var together []int
		// inf は、実行するテストを決めたミュータントで、感染したテストか、記録で決められないテストがあったかです(外した
		// テスト元の分を印に入れないよう、外したあとで planned と infected に足す)。
		inf := map[int]bool{}
		batch = slices.DeleteFunc(batch, func(i int) bool {
			r := &results[i]
			plan(s, r, e.cfg.NoInfection, cmp.Or(e.cfg.keepFast, fastTestLimit))
			u := r.unit(s)
			inf[i] = u.together || !u.uninfected
			if u.together {
				together = append(together, i)
				if len(s.cov.Failed) == 0 {
					// 単独の確かめでも落ちたテストを使うので、テスト元の全テストを一緒に実行する。Tests、AllTests、
					// テストのハッシュも、実際に実行する全テストにする(表示の数と JSON の coveredBy が KilledBy を含み、
					// キャッシュも実行した集合で確かめる)。
					u.tests, u.all = s.cov.Tests, true
					r.useUnits(r.units)
					r.testHashes = subset(pr.testHashes, r.Tests)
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
			bad, err := e.baselineTests(ctx, s, together)
			if err != nil {
				return nil, nil, err
			}
			drop(bad)
		}
		for i, v := range inf {
			if results[i].unit(s) != nil {
				planned[i] = true
				infected[i] = infected[i] || v
			}
		}
		warnings = appendNew(warnings, aloneWarnings(s, results, batch, e.cfg.NoInfection)...)
		// 上限は起動ごとに、その起動で実行するテストから決める(runMutants。testLimit と togetherLimit)。
		n, err := runMutants(ctx, e.tc, s, results, batch, e.cfg.Parallel, s == own, e.cfg.Timeout, e.cfg.Progress)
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
			ranTogether[i] = ranTogether[i] || results[i].unit(s).together
			ran[i] = true
			narrowed[i] = narrowed[i] || results[i].unit(s).picked
		}
		pending = slices.DeleteFunc(pending, func(i int) bool { return excluded(i) || results[i].Status != Survived })
	}
	// 印: Narrowed は、どの判定でも、通るテストの一部を感染しなかったので実行しなかったこと(--no-infection では
	// 使い回さない)。Uninfected は、Survived で、記録でどのテストも感染しなかったこと(遅いテストは実行せず、速い
	// テストは実行して通った。fastTestLimit)。
	for _, i := range toRun {
		if r := &results[i]; !excluded(i) && r.Status != NoCoverage {
			r.noInfection = e.cfg.NoInfection
			r.Narrowed = narrowed[i]
			r.Uninfected = r.Status == Survived && planned[i] && !infected[i]
		}
	}
	return results, warnings, nil
}

// failsAlone は、テスト元 s で、束 batch(results の添字)の単位のテストに、単独で通ることを記録でも単独の確かめでも
// 裏付けられなかったものがあるかを返します(plan は、その単位を全テストを一緒に実行する単位にする)。
func failsAlone(s *testSource, results []MutantResult, batch []int) bool {
	for _, i := range batch {
		for _, t := range results[i].unit(s).candidates() {
			if !s.recordedAlone(t) && !s.alone[t] {
				return true
			}
		}
	}
	return false
}

// aloneWarnings は、テスト元 s で束 batch(外したあとの results の添字)の判定に使う、単独で通ることを記録で
// 裏付けられなかったテストの警告を、テストごとに返します(名前の順)。
//
//   - 単独の確かめでも落ちたテスト(一緒に実行する単位で使う): aloneFailureWarning。外したテスト元のものは出さない
//     (外す警告と食い違う)。
//   - 記録のモードでは落ちたが、単独の確かめで通ったので、1 本ずつ単独で実行するテスト: recheckWarning。
//     --no-infection では記録しないので出しません。
func aloneWarnings(s *testSource, results []MutantResult, batch []int, noInf bool) []string {
	if len(s.cov.Failed) > 0 {
		return nil
	}
	failed, rechecked := map[string]bool{}, map[string]bool{}
	for _, i := range batch {
		u := results[i].unit(s)
		if u == nil {
			continue
		}
		if u.together {
			for _, t := range u.candidates() {
				if ok, done := s.alone[t]; done && !ok {
					failed[t] = true
				}
			}
			continue
		}
		for _, t := range u.pick {
			if !noInf && !s.recordedAlone(t) && s.alone[t] {
				rechecked[t] = true
			}
		}
	}
	var out []string
	for _, t := range slices.Sorted(maps.Keys(failed)) {
		out = append(out, aloneFailureWarning(s.path, t, noInf))
	}
	for _, t := range slices.Sorted(maps.Keys(rechecked)) {
		out = append(out, recheckWarning(s.path, t))
	}
	return out
}

// appendNew は、ws にない警告だけを足します。
func appendNew(ws []string, add ...string) []string {
	for _, w := range add {
		if !slices.Contains(ws, w) {
			ws = append(ws, w)
		}
	}
	return ws
}

// retryWarnings は、前回の警告 prev のうち、units のテストの確かめ直しの警告(coverRetryWarning)を返します。前回の
// 判定を 2 段目で使い回すとき、その判定を出した回にテストが測定で揺れていたら、今回の測定で一発で通っても、警告を
// 出し直すためです(使い回す判定は、
// 揺れたテストで出したもの)。出し直した警告は今回の記録にも残るので、その判定を使い回すあいだは出し続けます。
func retryWarnings(prev []string, units []runUnit) []string {
	var out []string
	for _, u := range units {
		for _, t := range u.tests {
			if w := coverRetryWarning(u.src.path, t); slices.Contains(prev, w) {
				out = append(out, w)
			}
		}
	}
	return out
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

// testLimit は、テスト元 s のテスト t だけを単独で実行する起動 1 回の既定の上限です。
// 3 × max(d, w) + 5 秒です。own は、s が判定するミュータントのパッケージ自身の
// テスト元であることです。
//
// d は t をカバレッジの測定で測った時間です。測定はミュータントの実行と同じ数を同時に動かすので、d には並列の負荷に
// よる遅れが入ります。確かめ直したテスト(coverage.Map.Retried)は、測定の回の時間と、確かめ直しの回の時間に並列の
// 数を掛けた値の長いほうです(LimitDuration)。
//
// w は、判定と同じ切り替え用のバイナリで、変異なしに t だけを実行して通った時間です(switchTook。記録の起動か単独の
// 確かめ)。d はカバレッジ用のバイナリで測るので、全ミュータントの計装が入った切り替え用のバイナリの遅さが入りません。
// 通り道のループに計装が多いテストでは、切り替え用のバイナリが 3 倍を超えて遅くなり、d だけで決めると、変異と
// 関係なくそのテストの起動がすべて時間切れになって、生き残るはずのミュータントが
// Timeout に化けます。
//
// 既定の道の w は記録のモードの時間で、記録のモードは場所ごとにミュータントの値も計算するので、計装の重いテストでは
// 素の切り替え用のバイナリより何倍も遅くなります(模型で測って 3.9 倍)。自分のテスト元では、w を T(s.took。同じ
// 切り替え用のバイナリで変異なしの全テストを 1 本だけ実行した時間)で抑えます。素のテスト 1 本の時間は、負荷が
// なければ T を超えないからです。これで、前の上限 3 × max(T, S) + 5 秒より
// 長くなりません。T は負荷のないときの値なので、前の形と同じ近似を持ちます。ほかのテスト元では、テスト 1 本の起動の前に
// 全テストの変異なしの実行をしているとは限らず、したかどうかが Run の組み立て(先に処理したパッケージ、一緒に実行
// する単位があったか)で変わるので、T で抑えません(同じミュータントの上限を、一緒に判定するミュータントで変えない
// ため)。記録のモードの重さのぶん上限が長くなりますが、判定は変わらず、止まらない
// ミュータントの待ちが延びるだけです。
//
// 同じミュータントのほかのテストの時間は入れません。起動 1 回で実行するのは t だけなので、ほかのテストの時間で
// 延ばしても、止まらないミュータントを待つ時間が延びるだけです(2026-12-12 まではミュータントの全テストの和と、
// 変異なしの全テストの時間の長いほうから決めた 1 つの値を、どの起動にも使っていた)。
func testLimit(s *testSource, t string, own bool) time.Duration {
	w := s.switchTook(t)
	if own && s.baselined {
		w = min(w, s.took)
	}
	return 3*max(s.cov.LimitDuration(t), w) + 5*time.Second
}

// togetherLimit は、テスト元 s の全テストを 1 つのプロセスで一緒に実行する起動 1 回の既定の上限です。S は測った
// 全テストの時間の和(LimitDuration の和)です。
//
// 判定するミュータントのパッケージ自身のテスト元(own。全テストの変異なしの実行を、上限を決める前に必ずしている)
// では、3 × min(P × T, max(T, S)) + 5 秒です。T(s.took)は変異なしの全テストを 1 本だけ実行した時間で、負荷の
// ないときの値なので、並列の数 P(parallel)を掛けて負荷を見込みます(同時に P 本動くとき、1 本が使える分は
// 少なくとも 1/P とみなす。確かめ直したテストの LimitDuration と同じ考え)。T だけでは、並列 6 で runner の
// 全テストが T の 3 倍を超え、偽の Timeout が出ました。min で、
// 前の上限 3 × max(T, S) + 5 秒(S には起動ごとの固定費がテストの数だけ入り、大きく出る)を超えないようにします。
//
// ほかのテスト元では、3 × max(S, T) + 5 秒です。S はカバレッジ用のバイナリで測った時間なので、計装の重いテストが
// あると、切り替え用のバイナリでは変異なしの全テストが 3S+5 を超え、その起動を使うミュータントが全部 Timeout に化け
// ます(テスト 1 本の起動の上限を、カバレッジの測定の時間だけで決めたときと同じ形)。一緒の起動の前には、そのテスト元の全テストの
// 変異なしの実行が必ず通っているので(pkgRun.run の baselineTests。落ちたら s を外す)、T はいつもあり、あるかないかが
// Run の組み立てで変わりません(2026-12-12 まで T を使わなかった理由は、上限をミュータントごとに 1 つ決めていた
// ころのもの)。自分のテスト元の式(P × T)は当てません。S は並列の負荷の下で測った時間の和なので、P × T < S の
// ときに、今までの 3 × S + 5 秒より短くしないためです。T がなければ(s.took が 0)、今までどおり 3 × S + 5 秒です。
func togetherLimit(s *testSource, own bool, parallel int) time.Duration {
	var sum time.Duration
	for _, t := range s.cov.Tests {
		sum += s.cov.LimitDuration(t)
	}
	if !own {
		return 3*max(sum, s.took) + 5*time.Second
	}
	return 3*min(time.Duration(max(parallel, 1))*s.took, max(s.took, sum)) + 5*time.Second
}

// keptRetryWarnings は、パッケージ pkg の前回の記録 prev のうち、今回判定しなかった(entries にない)記録が使った
// テストの確かめ直しの警告(coverRetryWarning)を、prev.Warnings と prev.Kept の順で返します。記録のテストは
// MutantResult.Tests の形です(pkg のテストは名前だけ、ほかのテスト元は「パッケージパス.テスト名」。テスト名にドットはない)。
func keptRetryWarnings(pkg string, prev *cache.Package, entries map[string]cache.Entry) []string {
	used := map[string]bool{}
	for k, e := range prev.Mutants {
		if _, ok := entries[k]; ok {
			continue
		}
		for _, t := range e.Tests {
			src := pkg
			if i := strings.LastIndex(t, "."); i >= 0 {
				src, t = t[:i], t[i+1:]
			}
			used[coverRetryWarning(src, t)] = true
		}
	}
	var out []string
	for _, w := range slices.Concat(prev.Warnings, prev.Kept) {
		if used[w] {
			out = appendNew(out, w)
		}
	}
	return out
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
// それらを含む次の実行は 1 段目に入らず、2 段目の条件で確かめ直します。警告は今回のものを Warnings に入れ、前回の
// 警告のうち、判定しなかった記録が使ったテストの確かめ直しの警告(coverRetryWarning)を Kept に残します
// (keptRetryWarnings。その記録を 2 段目で使い回すとき、retryWarnings が出し直すため)。
// Warnings に足すと、何も変えずにもう一度回した 1 段目で出し、その回の警告と食い違うので、分けて持ちます。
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
			var kept []string
			if prev := snap.Packages[pkg]; prev != nil {
				for k, e := range prev.Mutants {
					merged[k] = e
				}
				for _, w := range keptRetryWarnings(pkg, prev, entries) {
					if !slices.Contains(warnings[pkg], w) {
						kept = append(kept, w)
					}
				}
			}
			for k, e := range entries {
				merged[k] = e
			}
			snap.Packages[pkg] = &cache.Package{Mutants: merged, Warnings: warnings[pkg], Kept: kept}
			continue
		}
		snap.Packages[pkg] = &cache.Package{Mutants: entries, Warnings: warnings[pkg]}
	}
}
