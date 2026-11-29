package runner

import (
	"cmp"
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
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
func fingerprints(deps depSums, pkgs []*instrument.Package, env string) (map[string]string, map[string]map[string]string, error) {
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
	fps := map[string]string{}
	for _, p := range pkgs {
		fps[p.PkgPath] = identity.Hash(codeFP(p), testsAll[p.PkgPath])
	}
	return fps, tests, nil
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
// 記録のパッケージのハッシュが今回の fp と違うか、今回の上限 timeout が Timeout の記録の上限より長ければ、
// ok は false です。
// すでに外した変異の場所(excluded。前のパッケージのビルドで外したもの)は、記録を見ずに CompileError にします。
func reuseAll(mutants []instrument.Mutant, prev *cache.Package, excluded map[int]string, fp string, timeout time.Duration) ([]MutantResult, bool) {
	results := make([]MutantResult, len(mutants))
	for i, m := range mutants {
		if reason, ok := excluded[m.Site]; ok {
			results[i] = MutantResult{Mutant: m, Status: CompileError, Reason: reason}
			continue
		}
		e, ok := prev.Mutants[m.Key]
		if !ok || e.Fingerprint != fp || e.ScopeHash != m.ScopeHash || !e.WithinLimit(timeout) {
			return nil, false
		}
		st, ok := statusFromString(e.Status)
		if !ok {
			return nil, false
		}
		results[i] = MutantResult{
			Mutant: m, Status: st, Tests: e.Tests, AllTests: e.AllTests, KilledBy: e.KilledBy,
			Reason: e.Reason, Reused: true, testHashes: e.TestHashes, limit: e.Limit, defaultLimit: e.DefaultLimit,
		}
	}
	return results, true
}

// pkgRun は、前回と違うパッケージ 1 つを判定します(2 段目)。
type pkgRun struct {
	rep        *Report
	b          *builder
	tc         toolchain
	cfg        Config
	dir, tmp   string
	index      int
	p          *instrument.Package
	mutants    []instrument.Mutant
	prev       *cache.Package    // 前回の結果。なければ nil
	testHashes map[string]string // 今回のテストのハッシュ。キャッシュを使わないなら nil
}

// run はカバレッジを測り、前回の結果を使えないミュータントだけを実行します。
// 切り替え用のバイナリは、前回の記録がなければ(実行するミュータントがほぼ必ずある)カバレッジの測定と
// 同時にビルドし、記録があれば実行するミュータントがあるときだけビルドします。
func (pr *pkgRun) run(ctx context.Context) ([]MutantResult, []string, error) {
	p := pr.p
	results := make([]MutantResult, len(pr.mutants))
	if !hasTestFiles(p.Dir) {
		// テストがないので、どのミュータントにも通るテストがない。
		for i, m := range pr.mutants {
			results[i] = MutantResult{Mutant: m, Status: NoCoverage}
		}
		return results, nil, nil
	}
	bin := filepath.Join(pr.tmp, "bin", fmt.Sprintf("p%d.test", pr.index))
	covBin := filepath.Join(pr.tmp, "bin", fmt.Sprintf("p%d.cover.test", pr.index))
	if runtime.GOOS == "windows" {
		bin += ".exe"
		covBin += ".exe"
	}
	// 実行するミュータントは、先回りしないときと同じく、このビルドの前に外してあった場所で決める
	// (このビルドが場所を外したあとで失敗したら、エラーにするため)。
	excludedBeforeBuild := maps.Clone(pr.b.excluded)
	var early *job[struct{}]
	if pr.prev == nil {
		// 終わるまで builder にはこの仕事だけが触る。
		early = start(ctx, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, pr.b.build(ctx, p.PkgPath, bin)
		})
		// Windows では、動いている go が一時ディレクトリの片付けを邪魔するので、終わるのを待ってから戻る。
		defer early.stop()
	}
	pr.rep.CoverBuilds++
	if err := pr.tc.buildCover(ctx, pr.dir, p.PkgPath, covBin); err != nil {
		return nil, nil, err
	}
	cov, err := pr.tc.measure(ctx, covBin, p.Dir, p.PkgPath, filepath.Join(pr.tmp, "cover", strconv.Itoa(pr.index)), pr.cfg.Parallel)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", p.PkgPath, err)
	}
	var buildErr error
	if early != nil {
		_, buildErr = early.wait()
	}
	var warnings []string
	if len(cov.Failed) > 0 {
		warnings = append(warnings, isolatedFailureWarning(p.PkgPath, cov.Failed))
	}

	var toRun []int
	for i, m := range pr.mutants {
		if reason, ok := excludedBeforeBuild[m.Site]; ok {
			results[i] = MutantResult{Mutant: m, Status: CompileError, Reason: reason}
			continue
		}
		r := selectTests(m, cov)
		if r.Status == NoCoverage {
			results[i] = r
			continue
		}
		r.testHashes = subset(pr.testHashes, r.Tests)
		if pr.prev != nil {
			if e, ok := pr.prev.Mutants[m.Key]; ok && e.Reusable(m.ScopeHash, r.Tests, r.AllTests, pr.testHashes, pr.cfg.Timeout) {
				if st, ok := statusFromString(e.Status); ok {
					r.Status, r.KilledBy, r.Reused = st, e.KilledBy, true
					r.limit, r.defaultLimit = e.Limit, e.DefaultLimit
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

	if early == nil {
		buildErr = pr.b.build(ctx, p.PkgPath, bin)
	}
	if buildErr != nil {
		return nil, nil, buildErr
	}
	// ビルドで外れた変異の場所のミュータントは実行しない(最後に CompileError にする)。
	toRun = slices.DeleteFunc(toRun, func(i int) bool {
		_, ex := pr.b.excluded[results[i].Site]
		return ex
	})
	took, err := pr.tc.baseline(ctx, bin, p.Dir)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", p.PkgPath, err)
	}
	for _, i := range toRun {
		r := &results[i]
		r.defaultLimit = defaultLimit(took, r, cov)
		r.limit = cmp.Or(pr.cfg.Timeout, r.defaultLimit)
	}
	if err := runMutants(ctx, pr.tc, bin, p.Dir, results, toRun, pr.cfg.Parallel); err != nil {
		return nil, nil, err
	}
	pr.rep.TestRuns += len(toRun)
	return results, warnings, nil
}

// defaultLimit は、ミュータント r の実行 1 回の既定の上限です。baseline は変異なしで全テストを 1 本だけ
// 実行した時間です。cov.Durations はミュータントの実行と同じ数を同時に動かして測るので、並列の負荷による
// 遅れが入ります。
func defaultLimit(baseline time.Duration, r *MutantResult, cov *coverage.Map) time.Duration {
	tests := r.Tests
	if runsAll(r) {
		tests = cov.Tests
	}
	var sum time.Duration
	for _, t := range tests {
		sum += cov.Durations[t]
	}
	return 3*max(baseline, sum) + 5*time.Second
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
// partial にあるパッケージ(--since で一部のミュータントしか判定していない)は、前回の記録に
// キーごとに併合します。判定しなかったミュータントの記録は、前のパッケージのハッシュのまま残るので、
// それらを含む次の実行は 1 段目に入らず、2 段目の条件で確かめ直します。
func saveSnapshot(snap *cache.Snapshot, results []MutantResult, warnings map[string][]string, fps map[string]string, partial map[string]bool) {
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
		}
		if r.Status == Timeout {
			// 使い回した Timeout も、前の記録の上限を引き継ぐ(0 にすると、次の実行で上限を比べられない)。
			e.Limit, e.DefaultLimit = r.limit, r.defaultLimit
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
