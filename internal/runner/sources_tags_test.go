package runner

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ethiner/gomutator/internal/instrument"
)

// TestSourcesForBuildConstraints は、go list の結果(deps.local)があれば、今のビルドの設定(GOFLAGS の -tags、GOOS
// など)で使うテストファイルがあるパッケージだけをテスト元にすることを確かめます。テストファイルがビルド制約で
// 外れるパッケージ(//go:build integration のテストしかない、x_linux_test.go しかないなど)をテスト元にすると、
// go test -c がテストバイナリを作らず、実行全体がエラーで止まっていました。go list の結果がないパッケージは、
// これまでどおりディレクトリの *_test.go で見ます。
func TestSourcesForBuildConstraints(t *testing.T) {
	root := t.TempDir()
	var pkgs []*instrument.Package
	for _, name := range []string{"a", "b", "c", "d"} {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "x_test.go"), []byte("//go:build integration\n\npackage "+name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		pkgs = append(pkgs, &instrument.Package{PkgPath: "example.com/" + name, Dir: dir})
	}
	deps := depSums{local: map[string]*listedPkg{
		"example.com/a": {ImportPath: "example.com/a", Dir: pkgs[0].Dir, TestGoFiles: []string{"x_test.go"}},
		"example.com/b": {ImportPath: "example.com/b", Dir: pkgs[1].Dir}, // テストファイルはビルド制約で外れる
		"example.com/c": {ImportPath: "example.com/c", Dir: pkgs[2].Dir, XTestGoFiles: []string{"x_test.go"}},
		// d は go list の結果にない(ディレクトリで見る)
	}}
	got := slices.Sorted(maps.Keys(sourcesFor(pkgs, deps, false).byPath))
	if want := []string{"example.com/a", "example.com/c", "example.com/d"}; !slices.Equal(got, want) {
		t.Errorf("テスト元 = %v, want %v", got, want)
	}
	got = slices.Sorted(maps.Keys(sourcesFor(pkgs, depSums{}, false).byPath))
	if want := []string{"example.com/a", "example.com/b", "example.com/c", "example.com/d"}; !slices.Equal(got, want) {
		t.Errorf("go list の結果がないときのテスト元 = %v, want %v", got, want)
	}
}
