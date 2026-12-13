package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/identity"
)

// listedPkg は go list -json の出力のうち、使うフィールドです。
type listedPkg struct {
	ImportPath string
	Dir        string
	Standard   bool
	Module     *struct {
		Path      string
		Version   string
		Main      bool
		GoVersion string
		Replace   *struct{ Path, Version string }
	}
	Match    []string // パターンに一致したパッケージだけに付く
	GoFiles  []string
	CgoFiles []string
	// テストファイル(ビルド制約を満たすもの)
	TestGoFiles, XTestGoFiles []string
	// Go 以外のソース(go help list の一覧)
	CFiles, CXXFiles, MFiles, HFiles, FFiles, SFiles []string
	SwigFiles, SwigCXXFiles, SysoFiles               []string

	EmbedFiles      []string
	TestEmbedFiles  []string
	XTestEmbedFiles []string
	Deps            []string
}

// depHashes は、ソースの AST だけでは追えないものを、パッケージごとのハッシュにして返します。
//
//   - code: 宣言の AST に入らない、テストでないコードのファイル(outsideAST)と、コードの依存のモジュールの版
//     (modulesOf)。import する側のハッシュにも入れる。
//   - tests: テストだけが import する、ローカルのパッケージ(testutil など)のファイルと testdata と、
//     テストだけの依存のモジュールの版と、go:embed で埋め込むすべてのファイル(テストのものも含む)。
//     テストのハッシュの共通部分に入れるので、変わったら、そのパッケージのテストはすべて変わったとみなす。
//   - local: ローカルのパッケージの go list の出力。fingerprints が、import をたどって届かない依存を選ぶのに使う。
//   - testBins: ローカルのパッケージのテストバイナリ(go list の「X.test」)の依存。--cross-package で、テスト元が
//     リンクするパッケージを決めるのに使う(sourcesFor)。
//
// ローカルは、メインモジュールと、replace でディレクトリを指すモジュールです(isLocal)。標準ライブラリと
// 外部モジュールのファイルは読みません(外部モジュールは選ばれる版と go.sum で追います)。
// モジュールの版をパッケージごとに入れるのは、go list に出るモジュールがパターンで変わるためです
// (環境のキーに入れると、パターンを変えるたびに全部を捨てる)。
func depHashes(ctx context.Context, tc toolchain, dir string, patterns []string) (depSums, error) {
	out, err := tc.listDeps(ctx, dir, patterns)
	if err != nil {
		return depSums{}, err
	}
	byPath := map[string]*listedPkg{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p listedPkg
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return depSums{}, fmt.Errorf("go list の出力を読めません: %w", err)
		}
		byPath[p.ImportPath] = &p
	}
	// plain は角括弧を外した名前から引く表です。testutil が対象のパッケージを import していると、
	// go list はテスト用に作り直した「testutil [p.test]」だけを出し、素の testutil を出さないことがある。
	// ファイルはどちらも同じなので、素のものがなければ変種を使う。
	plain := map[string]*listedPkg{}
	for path, p := range byPath {
		name := stripVariant(path)
		if _, ok := plain[name]; !ok || name == path {
			plain[name] = p
		}
	}

	local := map[string]*listedPkg{}
	for name, p := range plain {
		if isLocal(p) && !strings.HasSuffix(name, ".test") {
			local[name] = p
		}
	}

	code, tests, testBins := map[string]string{}, map[string]string{}, map[string][]string{}
	for path, p := range byPath {
		if strings.Contains(path, " ") || strings.HasSuffix(path, ".test") || !isLocal(p) {
			continue // テスト用の変種、テストのメインパッケージ、標準ライブラリなど
		}
		codeOutside, err := hashFiles(p.Dir, p.outsideAST())
		if err != nil {
			return depSums{}, err
		}
		allEmbed, err := hashFiles(p.Dir, append(append(append([]string{}, p.EmbedFiles...), p.TestEmbedFiles...), p.XTestEmbedFiles...))
		if err != nil {
			return depSums{}, err
		}
		code[path] = identity.Hash(append([]string{codeOutside}, modulesOf(plain, p.Deps)...)...)

		// テストのバイナリの依存から、コードの依存とパッケージ自身を除いたものが、テストだけの依存。
		codeDeps := map[string]bool{path: true, path + "_test": true}
		for _, d := range p.Deps {
			codeDeps[stripVariant(d)] = true
		}
		var testDeps, testOnly []string
		if tp, ok := byPath[path+".test"]; ok {
			for _, d := range tp.Deps {
				d = stripVariant(d)
				testBins[path] = append(testBins[path], d)
				if codeDeps[d] {
					continue
				}
				testDeps = append(testDeps, d)
				if _, ok := local[d]; ok {
					testOnly = append(testOnly, d)
				}
			}
		}
		sort.Strings(testOnly)
		parts := append([]string{allEmbed}, modulesOf(plain, testDeps)...)
		for _, d := range slices.Compact(testOnly) {
			h, err := local[d].hashSource()
			if err != nil {
				return depSums{}, err
			}
			// テストのヘルパーは、自分の testdata を読むことがある(runtime.Caller でディレクトリを求めるなど)。
			td, err := cache.HashDir(filepath.Join(local[d].Dir, "testdata"))
			if err != nil {
				return depSums{}, err
			}
			parts = append(parts, d, h, td)
		}
		tests[path] = identity.Hash(parts...)
	}
	return depSums{code, tests, local, testBins}, nil
}

type depSums struct {
	code, tests map[string]string
	local       map[string]*listedPkg
	testBins    map[string][]string
}

// modulesOf は、パッケージ deps(go list の名前)のモジュールのうち、メインモジュールでないものの、パスと版と
// replace を並べて返します。go が選んだ版なので、どのモジュールの require でも、go.work の replace でも、
// vendor(modules.txt)でも変わります。
func modulesOf(plain map[string]*listedPkg, deps []string) []string {
	set := map[string]bool{}
	for _, d := range deps {
		q, ok := plain[stripVariant(d)]
		if !ok || q.Module == nil || q.Module.Main {
			continue
		}
		m := q.Module
		s := m.Path + " " + m.Version
		if m.Replace != nil {
			s += " => " + m.Replace.Path + " " + m.Replace.Version
		}
		set[s] = true
	}
	return slices.Sorted(maps.Keys(set))
}

// isLocal は、p がメインモジュール(go.work の各モジュールを含む)か、replace でディレクトリを指す
// モジュールのパッケージかを返します。どちらも go.sum に載らないので、ファイルの中身で追います。
func isLocal(p *listedPkg) bool {
	if p.Standard || p.Module == nil {
		return false
	}
	return p.Module.Main || p.Module.Replace != nil && p.Module.Replace.Version == ""
}

// outsideAST は、パッケージのビルドに使うファイルのうち、宣言の AST(fingerprints)に入らないものです。
// cgo の Go ファイル(go/packages は cgo が書き換えたあとのファイルの構文を返し、instrument はそれを外す。
// C のコードは import "C" の前のコメントに書くので、生のバイト列で比べる)、go:embed のファイル、Go 以外のソースです。
func (p *listedPkg) outsideAST() []string {
	return slices.Concat(p.CgoFiles, p.EmbedFiles, p.CFiles, p.CXXFiles, p.MFiles, p.HFiles, p.FFiles,
		p.SFiles, p.SwigFiles, p.SwigCXXFiles, p.SysoFiles)
}

// hashSource は、パッケージのコードのファイル(GoFiles と outsideAST)の、名前と中身のハッシュに、
// モジュールの言語の版(go.mod の go の行。for の変数の扱いなどを決める)を足したものです。環境のキーに go.mod が
// 入るのは単一のモジュールのメインモジュールだけなので、replace で指すモジュールと go.work のモジュールの言語の版は、
// ここと fingerprints でしか追えません。go.mod のファイルは読みません。vendor の中のモジュールでは go list が Module.GoMod を
// 空にし、言語の版は vendor/modules.txt から入れます。
func (p *listedPkg) hashSource() (string, error) {
	h, err := hashFiles(p.Dir, slices.Concat(p.GoFiles, p.outsideAST()))
	if err != nil {
		return "", err
	}
	return identity.Hash(h, "go "+p.Module.GoVersion), nil
}

// testFiles は、今のビルドの設定で使うテストファイル(TestGoFiles と XTestGoFiles)です。すべてビルド制約で外れる
// ときも nil でなく空を返します(cache.TestHashes は、nil ならディレクトリの *_test.go をすべて読む)。
func (p *listedPkg) testFiles() []string {
	return append(append([]string{}, p.TestGoFiles...), p.XTestGoFiles...)
}

// stripVariant は「example.com/p [example.com/p.test]」から「example.com/p」を取り出します。
func stripVariant(path string) string {
	if i := strings.Index(path, " ["); i >= 0 {
		return path[:i]
	}
	return path
}

// hashFiles は dir の中の files(dir からの相対パス)の名前と中身のハッシュを返します。
func hashFiles(dir string, files []string) (string, error) {
	sorted := append([]string{}, files...)
	sort.Strings(sorted)
	parts := make([]string, 0, 2*len(sorted))
	for _, f := range sorted {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
		if err != nil {
			return "", err
		}
		parts = append(parts, f, identity.Hash(string(b)))
	}
	return identity.Hash(parts...), nil
}
