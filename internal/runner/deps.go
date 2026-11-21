package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/ethiner/gomutator/internal/identity"
)

// listedPkg は go list -json の出力のうち、使うフィールドです。
type listedPkg struct {
	ImportPath      string
	Dir             string
	Standard        bool
	Module          *struct{ Main bool }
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
//   - tests: テストだけが import する、メインモジュールのパッケージ(testutil など)のファイルと、
//     go:embed で埋め込むすべてのファイル(テストのものも含む)。テストのハッシュの共通部分に入れるので、
//     変わったら、そのパッケージのテストはすべて変わったとみなす。
//
// 標準ライブラリと外部モジュールは含めません(外部モジュールは go.mod と go.sum で追います)。
func depHashes(ctx context.Context, dir string, patterns []string) (code, tests map[string]string, err error) {
	args := append([]string{"list", "-deps", "-test",
		"-json=ImportPath,Dir,Standard,Module,GoFiles,CgoFiles,EmbedFiles,TestEmbedFiles,XTestEmbedFiles,Deps"}, patterns...)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, nil, fmt.Errorf("go list で依存を調べられませんでした: %w\n%s", err, stderr.String())
	}
	byPath := map[string]*listedPkg{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p listedPkg
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, nil, fmt.Errorf("go list の出力を読めません: %w", err)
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

	code, tests = map[string]string{}, map[string]string{}
	for path, p := range byPath {
		if strings.Contains(path, " ") || strings.HasSuffix(path, ".test") || !isMainModule(p) {
			continue // テスト用の変種、テストのメインパッケージ、標準ライブラリなど
		}
		codeEmbed, err := hashFiles(p.Dir, p.EmbedFiles)
		if err != nil {
			return nil, nil, err
		}
		allEmbed, err := hashFiles(p.Dir, append(append(append([]string{}, p.EmbedFiles...), p.TestEmbedFiles...), p.XTestEmbedFiles...))
		if err != nil {
			return nil, nil, err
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
				if q, ok := plain[d]; ok && !codeDeps[d] && isMainModule(q) && !strings.HasSuffix(d, ".test") {
					testOnly = append(testOnly, d)
				}
			}
		}
		sort.Strings(testOnly)
		parts := []string{allEmbed}
		for _, d := range slices.Compact(testOnly) {
			q := plain[d]
			h, err := hashFiles(q.Dir, append(append(append([]string{}, q.GoFiles...), q.CgoFiles...), q.EmbedFiles...))
			if err != nil {
				return nil, nil, err
			}
			parts = append(parts, d, h)
		}
		tests[path] = identity.Hash(parts...)
	}
	return code, tests, nil
}

func isMainModule(p *listedPkg) bool {
	return !p.Standard && p.Module != nil && p.Module.Main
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
