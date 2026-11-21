package runner

import (
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/identity"
	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/mutators"
)

// mutatorsDesc は、mutator の置換の表を文字列にしたものです。変わったらキャッシュを捨てます。
// どの mutator を使うか(Config.Mutators)は入れません。一部の mutator だけを使う実行は、--since と
// 同じく一部のミュータントだけを判定する実行として、前回の記録にキーごとに併合します。
func mutatorsDesc() string {
	var b strings.Builder
	for _, op := range mutators.Comparisons {
		fmt.Fprintf(&b, " %s>%v", op, mutators.RORReplacements(op))
	}
	for _, op := range mutators.Arith {
		r, _ := mutators.AORReplacement(op)
		fmt.Fprintf(&b, " %s>%s", op, r)
	}
	return b.String()
}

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
// 変えても、import する側の結果は変わらないため)。今回読み込んでいない import 先(標準ライブラリ、
// 外部モジュール、対象外のパッケージ)は含めません。外部モジュールの変化は go.mod と go.sum で
// env に入ります。
//
// ソースの AST だけでは追えないもの(go:embed のファイルと、テストだけが import するメインモジュールの
// パッケージ)は depHashes で求めて足します。
func fingerprints(ctx context.Context, dir string, patterns []string, pkgs []*instrument.Package, env string) (map[string]string, map[string]map[string]string, error) {
	codeDeps, testDeps, err := depHashes(ctx, dir, patterns)
	if err != nil {
		return nil, nil, err
	}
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
		parts := append([]string{env, p.PkgPath, p.Name, "embed " + codeDeps[p.PkgPath]}, decls...)
		th, all, err := cache.TestHashes(p.Dir, testDeps[p.PkgPath])
		if err != nil {
			return nil, nil, err
		}
		tests[p.PkgPath] = th
		testsAll[p.PkgPath] = all
		own[p.PkgPath] = identity.Hash(parts...)
	}
	// code は、テストでないソースと、import 先の code をまとめたものです。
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
		code[p.PkgPath] = identity.Hash(parts...)
		return code[p.PkgPath]
	}
	fps := map[string]string{}
	for _, p := range pkgs {
		fps[p.PkgPath] = identity.Hash(codeFP(p), testsAll[p.PkgPath])
	}
	return fps, tests, nil
}

// reuseAll は、mutants の結果を前回の記録から作ります(1 段目)。どれか 1 つでも、記録がないか、
// 記録のパッケージのハッシュが今回の fp と違えば、ok は false です。
// 型検査で包めないとわかった比較(excluded)は、毎回 CompileError として求め直します。
func reuseAll(mutants []instrument.Mutant, prev *cache.Package, excluded map[int]string, fp string) ([]MutantResult, bool) {
	results := make([]MutantResult, len(mutants))
	for i, m := range mutants {
		if reason, ok := excluded[m.Site]; ok {
			results[i] = MutantResult{Mutant: m, Status: CompileError, Reason: reason}
			continue
		}
		e, ok := prev.Mutants[m.Key]
		if !ok || e.Fingerprint != fp || e.ScopeHash != m.ScopeHash {
			return nil, false
		}
		st, ok := statusFromString(e.Status)
		if !ok {
			return nil, false
		}
		results[i] = MutantResult{
			Mutant: m, Status: st, Tests: e.Tests, AllTests: e.AllTests, KilledBy: e.KilledBy,
			Reason: e.Reason, Reused: true, testHashes: e.TestHashes,
		}
	}
	return results, true
}

// pkgRun は、前回と違うパッケージ 1 つを判定します(2 段目)。
type pkgRun struct {
	rep        *Report
	b          *builder
	cfg        Config
	dir, tmp   string
	index      int
	p          *instrument.Package
	mutants    []instrument.Mutant
	prev       *cache.Package    // 前回の結果。なければ nil
	testHashes map[string]string // 今回のテストのハッシュ。キャッシュを使わないなら nil
}

// run はカバレッジを測り、前回の結果を使えないミュータントだけを実行します。
// 切り替え用のバイナリは、実行するミュータントがあるときだけビルドします。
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
	pr.rep.CoverBuilds++
	if err := coverage.Build(ctx, pr.dir, p.PkgPath, covBin, environ(-1)); err != nil {
		return nil, nil, err
	}
	cov, err := coverage.Measure(ctx, covBin, p.Dir, p.PkgPath, filepath.Join(pr.tmp, "cover", strconv.Itoa(pr.index)), environ(-1), pr.cfg.Parallel)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", p.PkgPath, err)
	}
	var warnings []string
	if len(cov.Failed) > 0 {
		warnings = append(warnings, isolatedFailureWarning(p.PkgPath, cov.Failed))
	}

	var toRun []int
	for i, m := range pr.mutants {
		if reason, ok := pr.b.excluded[m.Site]; ok {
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
			if e, ok := pr.prev.Mutants[m.Key]; ok && e.Reusable(m.ScopeHash, r.Tests, r.AllTests, pr.testHashes) {
				if st, ok := statusFromString(e.Status); ok {
					r.Status, r.KilledBy, r.Reused = st, e.KilledBy, true
					results[i] = r
					continue
				}
			}
		}
		results[i] = r
		toRun = append(toRun, i)
	}
	if len(toRun) == 0 {
		return results, warnings, nil
	}

	if err := pr.b.build(ctx, p.PkgPath, bin); err != nil {
		return nil, nil, err
	}
	// ビルドで外れた比較のミュータントは実行しない(最後に CompileError にする)。
	toRun = slices.DeleteFunc(toRun, func(i int) bool {
		_, ex := pr.b.excluded[results[i].Site]
		return ex
	})
	took, err := Baseline(ctx, bin, p.Dir)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", p.PkgPath, err)
	}
	timeout := pr.cfg.Timeout
	if timeout == 0 {
		timeout = 3*took + 5*time.Second
	}
	if err := runMutants(ctx, bin, p.Dir, results, toRun, timeout, pr.cfg.Parallel); err != nil {
		return nil, nil, err
	}
	pr.rep.TestRuns += len(toRun)
	return results, warnings, nil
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
		byPkg[r.PkgPath][r.Key] = cache.Entry{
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
