package runner

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
)

// testSource は、テストを使うパッケージ(テスト元)1 つです。カバレッジと切り替え用のバイナリと変異なしの実行は、
// 必要になってから、1 回の Run で 1 回だけです(--cross-package では、ほかのパッケージの判定でも使い回す)。
type testSource struct {
	path, dir string
	index     int      // 一時ファイルの名前に使う
	links     []string // テストバイナリがリンクする、変異の対象として読み込んだパッケージ(-coverpkg。インポートパスの順)
	goVersion string   // 読み込んでいないテスト元のモジュールの言語の版(go list の Module.GoVersion)
	code      string   // 自分のテストでないコードのハッシュ(import 先を含めない。--cross-package で、キャッシュを使うとき。fingerprints が入れる)

	cov     *coverage.Map // カバレッジ。測っていなければ nil
	warning string        // 単独で実行すると失敗するテストがあったときの警告
	// covErr は、カバレッジ用のビルドか、テストの一覧の取得が失敗したときのエラーで(1 回の Run で 1 回だけ試す)、
	// covWarning はそのときにほかのパッケージの判定で出す警告です。
	covErr     error
	covWarning string
	// rec は、テストごとの感染の記録です(runEnv.record。記録したテストだけ。1 回の Run で 1 回)。
	rec map[string]*testRecord
	// alone は、テストを切り替え用のバイナリで変異なしに単独で実行して通ったかです(runEnv.checkAlone。記録が取れ
	// なかったテストと、--no-infection で使うテストだけ。テストごとに 1 回の Run で 1 回)。
	alone map[string]bool
	// aloneWarning は、単独の確かめで落ちたテストがあったときの警告です(checkAlone。そのテストを使う単位は、
	// 全テストを一緒に実行する)。
	aloneWarning string
	bin          string        // 切り替え用のバイナリ。ビルドしていなければ空
	took         time.Duration // 変異なしで全テストを 1 本だけ実行した時間(baselined が true のとき)
	// passedRuns は、変異なしの一部のテストの実行(runEnv.baselineTests)で、一緒に実行して通ったテストの組です。
	// failedSets は、一緒に実行して落ちたテストの組(setKey)と、最初に失敗したテストの名前です。baselined なら使いません。
	passedRuns []map[string]bool
	failedSets map[string]string
	// baselined は、変異なしの全テストの実行が通ったことを表します。baselineErr は、変異なしの実行(全テストか、
	// 一部のテスト)が失敗したときのエラーで(1 回の Run で 1 回だけ。そのあとは試さない)、baselineWarning は
	// そのときにほかのパッケージの判定で出す警告です。
	baselined       bool
	baselineErr     error
	baselineWarning string
}

func (s *testSource) binPath(tmp, kind string) string {
	bin := filepath.Join(tmp, "bin", fmt.Sprintf("s%d.%stest", s.index, kind))
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	return bin
}

// testName は、テスト元 s のテスト name を、パッケージ pkg のミュータントの Tests と KilledBy に入れる形にします。
// pkg 自身のテストは名前だけ、ほかのパッケージのテストは「パッケージパス.テスト名」です(TestID)。
func (s *testSource) testName(pkg, name string) string {
	if s.path == pkg {
		return name
	}
	return s.path + "." + name
}

// TestID は、パッケージ pkgPath のミュータントの MutantResult.Tests と KilledBy の 1 つを、
// 「パッケージパス.テスト名」の形にして返します。Tests には、そのパッケージのテストは名前だけで、
// ほかのパッケージのテスト(--cross-package)は「パッケージパス.テスト名」で入っています。
// テスト名(Test、Example、Fuzz で始まる名前)にドットは入らないので、ドットのあるなしで分けられます。
func TestID(pkgPath, test string) string {
	if strings.Contains(test, ".") {
		return test
	}
	return pkgPath + "." + test
}

// sourceSet は、1 回の Run のテスト元です。
type sourceSet struct {
	cross  bool // Config.CrossPackage
	all    bool // 全部の範囲(Config.CrossUncovered でない。cross のときだけ意味がある)
	byPath map[string]*testSource
	sorted []*testSource // インポートパスの順
}

// sourcesFor は、今回のテスト元を決めます。
//
// 読み込んだパッケージは、ディレクトリにテストファイル(*_test.go)があればテスト元です。リンク先は自分自身です。
// cross なら、go list の deps から、テストバイナリ(X.test)がリンクする読み込んだパッケージをリンク先に足し、
// パターンに一致した(Match が空でない)ローカルのパッケージのうち、読み込んでいないもの(テストファイルだけの
// パッケージなど)も、テストファイルがあって読み込んだパッケージを 1 つ以上リンクすれば、テスト元にします。
func sourcesFor(pkgs []*instrument.Package, deps depSums, cross bool) *sourceSet {
	set := &sourceSet{cross: cross, byPath: map[string]*testSource{}}
	loaded := map[string]bool{}
	for _, p := range pkgs {
		loaded[p.PkgPath] = true
	}
	linksOf := func(path string) []string {
		var links []string
		for _, d := range deps.testBins[path] {
			if loaded[d] && d != path {
				links = append(links, d)
			}
		}
		return links
	}
	for _, p := range pkgs {
		if !hasTestFiles(p.Dir) {
			continue
		}
		s := &testSource{path: p.PkgPath, dir: p.Dir, links: []string{p.PkgPath}}
		if cross {
			s.links = append(s.links, linksOf(p.PkgPath)...)
		}
		set.byPath[p.PkgPath] = s
	}
	if cross {
		for path, lp := range deps.local {
			if loaded[path] || len(lp.Match) == 0 || len(lp.TestGoFiles)+len(lp.XTestGoFiles) == 0 {
				continue
			}
			links := linksOf(path)
			if len(links) == 0 {
				continue // -coverpkg を空にしない。どのミュータントの判定にも使わない
			}
			s := &testSource{path: path, dir: lp.Dir, links: links}
			if lp.Module != nil {
				s.goVersion = lp.Module.GoVersion
			}
			set.byPath[path] = s
		}
	}
	for _, s := range set.byPath {
		sort.Strings(s.links)
		s.links = slices.Compact(s.links)
		set.sorted = append(set.sorted, s)
	}
	sort.Slice(set.sorted, func(i, j int) bool { return set.sorted[i].path < set.sorted[j].path })
	for i, s := range set.sorted {
		s.index = i
	}
	return set
}

// linking は、パッケージ pkg のミュータントの判定に使うテスト元を返します。pkg 自身を先にし、残りは
// インポートパスの順です。cross でなければ pkg 自身だけです。
func (set *sourceSet) linking(pkg string) []*testSource {
	var out []*testSource
	if s, ok := set.byPath[pkg]; ok {
		out = append(out, s)
	}
	if !set.cross {
		return out
	}
	for _, s := range set.sorted {
		if s.path != pkg && slices.Contains(s.links, pkg) {
			out = append(out, s)
		}
	}
	return out
}

// runUnit は、ミュータント 1 個をテスト元 1 つで実行する単位です。
type runUnit struct {
	src   *testSource
	tests []string // 実行するテストの名前(パッケージパスを付けない)
	all   bool     // src の全テストを実行する(位置からテストがわからないか、単独で失敗するテストがある)
	// pick は、1 本ずつ単独で実行するテストを、実行する順(測った時間の短い順)に並べたものです(plan)。記録で
	// 感染しなかったテストは入りません。picked は、通るテストのどれかを感染しなかったので外したことです(Narrowed の印)。
	// pick が空で together でなければ、このテスト元では実行しません。上限、Tests、テストのハッシュは、外す前の
	// tests で決めます。
	pick   []string
	picked bool
	// together は、単独でなく、テスト元の全テストを 1 つのプロセスで一緒に実行することです(単独で落ちるテストの
	// あるテスト元の、テストを単独で実行する前と同じ実行)。単独で落ちるテストのあるテスト元と、記録が取れず単独の確かめでも落ちた
	// テストを使う単位です。全テストの
	// 変異なしの実行で裏付けます(一部の組にすると、単独で落ちるテストだけの組が変異と関係なく落ちる)。
	together bool
}

// runsAll は、全テストを対象にするかを返します(上限と、ほかのテスト元の変異なしの確かめで使う)。一緒に実行する
// 単位と、正規表現が 16 KiB を超えるときも全テストです。
func (u *runUnit) runsAll() bool {
	return u.all || u.together || len(coverage.RunPattern(u.tests)) > maxRunPattern
}

// unit は、ミュータント r のテスト元 s での実行の単位を返します。
func (r *MutantResult) unit(s *testSource) *runUnit {
	for i := range r.units {
		if r.units[i].src == s {
			return &r.units[i]
		}
	}
	return nil
}

// useUnits は、r の実行の単位を units にし、Tests と AllTests をそれから決めます。units が空なら NoCoverage です。
func (r *MutantResult) useUnits(units []runUnit) {
	r.units, r.Tests, r.AllTests = units, nil, len(units) > 0
	for _, u := range units {
		r.AllTests = r.AllTests && u.all
		for _, t := range u.tests {
			r.Tests = append(r.Tests, u.src.testName(r.PkgPath, t))
		}
	}
	if len(units) == 0 {
		r.Status = NoCoverage
	}
}
