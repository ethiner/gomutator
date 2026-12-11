package runner

import (
	"context"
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

// tagsModule は、テストがビルドタグ(integration)の付いたファイルにしかないパッケージ integ と、ふつうのテストのある
// パッケージ a のモジュールです。
var tagsModule = map[string]string{
	"go.mod":            "module example.com/tg\n\ngo 1.22\n",
	"a/a.go":            "package a\n\nfunc Pos(x int) bool { return x > 0 }\n",
	"a/a_test.go":       "package a\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) {\n\tif !Pos(1) || Pos(0) {\n\t\tt.Fatal(\"Pos\")\n\t}\n}\n",
	"integ/integ.go":    "package integ\n\nfunc Neg(x int) bool { return x < 0 }\n",
	"integ/x_test.go":   "//go:build integration\n\npackage integ\n\nimport \"testing\"\n\nfunc TestNeg(t *testing.T) {\n\tif !Neg(-1) || Neg(0) {\n\t\tt.Fatal(\"Neg\")\n\t}\n}\n",
	"integ/doc_test.go": "//go:build integration\n\npackage integ_test\n",
}

// TestRunBuildConstraintsReal は、本物の go で、タグの付いたテストしかないパッケージを、タグを付けずに回しても
// 実行全体が止まらず(そのパッケージは NoCoverage)、テストファイルがすべて外れることを警告することを
// 確かめます。go list の結果でテスト元を決める直しは、Run が go list を待ってからテスト元を
// 決めることに頼るので、sourcesFor の単体のテストだけでは、その配線を戻しても通ってしまう。キャッシュを使う回
// (CLI と同じ)と使わない回の両方で見ます。警告は毎回ソースから決め、前回の結果を使い回す回にも 1 度だけ出します。
func TestRunBuildConstraintsReal(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, tagsModule)
	warning := "example.com/tg/integ のテストファイルは、今のビルドの設定(GOFLAGS の -tags、GOOS など)ですべて外れるので、テストのないパッケージとして判定します(タグの付いたテストを使うなら、GOFLAGS=-tags=… を付けて実行してください)"
	for _, c := range []struct {
		name  string
		cache string
	}{
		{"キャッシュあり", filepath.Join(dir, ".gomutator")},
		{"キャッシュあり(使い回す回)", filepath.Join(dir, ".gomutator")},
		{"キャッシュなし", ""},
	} {
		rep, err := Run(context.Background(), Config{Parallel: testParallel, Dir: dir, CacheDir: c.cache})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var integ, killed int
		for _, r := range rep.Results {
			switch {
			case r.PkgPath == "example.com/tg/integ" && r.Status != NoCoverage:
				t.Errorf("%s: integ の %s %s→%s が %v, want NoCoverage", c.name, r.Mutator, r.Original, r.Replacement, r.Status)
			case r.PkgPath == "example.com/tg/integ":
				integ++
			case r.Status == Killed:
				killed++
			}
		}
		if integ == 0 || killed == 0 {
			t.Errorf("%s: integ の NoCoverage %d 個、a の Killed %d 個; want どちらも 1 個以上", c.name, integ, killed)
		}
		if n := slices.Index(rep.Warnings, warning); n < 0 || slices.Index(rep.Warnings[n+1:], warning) >= 0 {
			t.Errorf("%s: 警告 = %q, want %q を 1 度", c.name, rep.Warnings, warning)
		}
	}
}

// TestHasTestFilesIgnored は、go がビルドの設定と関係なくいつも無視するファイル(_ と . で始まる名前。テストを一時的に
// 止めた _x_test.go、エディタのロックファイルの .#x_test.go)を、テストファイルに数えないことを確かめます
// (数えると、タグを付けても変わらないのに「ビルドの設定ですべて外れる」と警告していた)。
func TestHasTestFilesIgnored(t *testing.T) {
	for _, c := range []struct {
		files []string
		want  bool
	}{
		{[]string{"a.go", "_scratch_test.go"}, false},
		{[]string{"a.go", ".#a_test.go"}, false},
		{[]string{"a.go", "_scratch_test.go", "a_test.go"}, true},
		{[]string{"a.go"}, false},
	} {
		dir := t.TempDir()
		for _, f := range c.files {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("package p\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := hasTestFiles(dir); got != c.want {
			t.Errorf("%v: hasTestFiles = %v, want %v", c.files, got, c.want)
		}
	}
}
