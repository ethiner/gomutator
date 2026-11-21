package instrument

import (
	"errors"
	"fmt"
	"go/ast"
	"strings"

	"golang.org/x/tools/go/packages"
)

// Load は dir を基準に patterns のパッケージを読み込み、型検査します。
// テストファイルは読み込みません(変異の対象はテストでないソースだけです)。
func Load(dir string, patterns []string) ([]*Package, error) {
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedModule,
		Dir: dir,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return nil, fmt.Errorf("パッケージを読み込めませんでした: %w", err)
	}
	var msgs []string
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		for _, e := range p.Errors {
			msgs = append(msgs, e.Error())
		}
	})
	if len(msgs) > 0 {
		return nil, errors.New("パッケージにエラーがあります:\n" + strings.Join(msgs, "\n"))
	}
	out := make([]*Package, 0, len(pkgs))
	for _, p := range pkgs {
		// cgo が生成したファイルなどを除き、GoFiles にある元ファイルだけを対象にする。
		goFiles := map[string]bool{}
		for _, f := range p.GoFiles {
			goFiles[f] = true
		}
		var files []*ast.File
		for _, f := range p.Syntax {
			if goFiles[p.Fset.File(f.Pos()).Name()] {
				files = append(files, f)
			}
		}
		if len(files) == 0 {
			continue
		}
		goVersion, goMod := "", ""
		if p.Module != nil {
			goVersion, goMod = p.Module.GoVersion, p.Module.GoMod
		}
		out = append(out, &Package{
			PkgPath:   p.PkgPath,
			Name:      p.Name,
			Dir:       p.Dir,
			GoVersion: goVersion,
			GoMod:     goMod,
			Fset:      p.Fset,
			Files:     files,
			Types:     p.Types,
			Info:      p.TypesInfo,
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("対象のパッケージが見つかりません: %s", strings.Join(patterns, " "))
	}
	return out, nil
}
