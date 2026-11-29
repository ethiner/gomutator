package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/ethiner/gomutator/internal/identity"
)

// listedPkg は go list -json の出力のうち、使うフィールドです。
type listedPkg struct {
	ImportPath string
	Dir        string
	Standard   bool
	Module     *struct {
		Main      bool
		GoMod     string
		GoVersion string
		Replace   *struct{ Version string }
	}
	GoFiles         []string
	CgoFiles        []string
	EmbedFiles      []string
	TestEmbedFiles  []string
	XTestEmbedFiles []string
	Deps            []string
}

// depHashes は、ソースの AST だけでは追えないものを、パッケージごとのハッシュにして返します。
//
//   - code: go:embed で埋め込むファイル(テストでないコードのもの)。import する側のハッシュにも入れる。
//   - tests: テストだけが import する、ローカルのパッケージ(testutil など)のファイルと、
//     go:embed で埋め込むすべてのファイル(テストのものも含む)。テストのハッシュの共通部分に入れるので、
//     変わったら、そのパッケージのテストはすべて変わったとみなす。
//   - local: ローカルのパッケージの go list の出力。fingerprints が、import をたどって届かない依存を選ぶのに使う。
//
// ローカルは、メインモジュールと、replace でディレクトリを指すモジュールです(isLocal)。標準ライブラリと
// 外部モジュールは含めません(外部モジュールは go.mod と go.sum で追います)。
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

	code, tests := map[string]string{}, map[string]string{}
	for path, p := range byPath {
		if strings.Contains(path, " ") || strings.HasSuffix(path, ".test") || !isLocal(p) {
			continue // テスト用の変種、テストのメインパッケージ、標準ライブラリなど
		}
		codeEmbed, err := hashFiles(p.Dir, p.EmbedFiles)
		if err != nil {
			return depSums{}, err
		}
		allEmbed, err := hashFiles(p.Dir, append(append(append([]string{}, p.EmbedFiles...), p.TestEmbedFiles...), p.XTestEmbedFiles...))
		if err != nil {
			return depSums{}, err
		}
		code[path] = codeEmbed

		// テストのバイナリの依存から、コードの依存とパッケージ自身を除いたものが、テストだけの依存。
		codeDeps := map[string]bool{path: true, path + "_test": true}
		for _, d := range p.Deps {
			codeDeps[stripVariant(d)] = true
		}
		var testOnly []string
		if tp, ok := byPath[path+".test"]; ok {
			for _, d := range tp.Deps {
				d = stripVariant(d)
				if _, ok := local[d]; ok && !codeDeps[d] {
					testOnly = append(testOnly, d)
				}
			}
		}
		sort.Strings(testOnly)
		parts := []string{allEmbed}
		for _, d := range slices.Compact(testOnly) {
			h, err := local[d].hashSource()
			if err != nil {
				return depSums{}, err
			}
			parts = append(parts, d, h)
		}
		tests[path] = identity.Hash(parts...)
	}
	return depSums{code, tests, local}, nil
}

type depSums struct {
	code, tests map[string]string
	local       map[string]*listedPkg
}

// isLocal は、p がメインモジュール(go.work の各モジュールを含む)か、replace でディレクトリを指す
// モジュールのパッケージかを返します。どちらも go.sum に載らないので、ファイルの中身で追います。
func isLocal(p *listedPkg) bool {
	if p.Standard || p.Module == nil {
		return false
	}
	return p.Module.Main || p.Module.Replace != nil && p.Module.Replace.Version == ""
}

// hashSource は、パッケージのコードのファイル(cgo を含む)と go:embed のファイルの、名前と中身のハッシュです。
// モジュールの言語の版(go.mod の go の行。for の変数の扱いなどを決める)と、go.mod の中身も入れます。
// 環境のキーに入るのは読み込んだパッケージの go.mod だけなので、replace で指すモジュールと、go.work の
// ほかのモジュールの go.mod は、ここでしか追えません。vendor の中のモジュールでは、go list は GoMod を空にし、
// 言語の版を vendor/modules.txt から GoVersion に入れるので、go.mod は読みません(ビルドも読まない)。
func (p *listedPkg) hashSource() (string, error) {
	h, err := hashFiles(p.Dir, append(append(append([]string{}, p.GoFiles...), p.CgoFiles...), p.EmbedFiles...))
	if err != nil {
		return "", err
	}
	parts := []string{h, "go " + p.Module.GoVersion}
	if p.Module.GoMod != "" {
		b, err := os.ReadFile(p.Module.GoMod)
		if err != nil {
			return "", err
		}
		parts = append(parts, "go.mod", string(b))
	}
	return identity.Hash(parts...), nil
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
