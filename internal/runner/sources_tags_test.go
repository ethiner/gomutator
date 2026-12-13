package runner

import (
	"context"
	"maps"
	"os"
	"os/exec"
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

// constrainedTestsModule は、反対のビルド制約を持つ 2 つのテストファイルに、同じ名前のテスト TestPos がある
// モジュールです。今のビルドの設定(タグなし)で使うのは a_on_test.go で、名前の順で後ろの b_off_test.go は外れます。
var constrainedTestsModule = map[string]string{
	"go.mod":        "module example.com/ct\n\ngo 1.22\n",
	"ct.go":         "package ct\n\nfunc Pos(x int) bool { return x > 0 }\n",
	"a_on_test.go":  "//go:build !gm_off\n\npackage ct\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) { _ = Pos(1) }\n",
	"b_off_test.go": "//go:build gm_off\n\npackage ct\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) {\n\tif !Pos(1) || Pos(0) {\n\t\tt.Fatal(\"Pos\")\n\t}\n}\n",
}

// TestRunTestHashesBuildConstraints は、ビルド制約で外れるテストファイルを、テストのハッシュに入れないことを
// 確かめます。ディレクトリの *_test.go をすべて読んでいたので、外れる b_off_test.go の TestPos が、
// 使う a_on_test.go の TestPos のハッシュを上書きしていました。a_on_test.go の TestPos を書き換えても、2 段目で
// 「TestPos は変わっていない」とみなし、書き換えたテストを一度も実行せずに前回の Survived を使い回していた。
// 逆に、外れるほうの TestPos を変えても、前回の結果を使い回します(読むのは go list が出すテストファイルだけ)。
func TestRunTestHashesBuildConstraints(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, constrainedTestsModule, map[string][]*fakeTest{
		"example.com/ct": {{name: "TestPos", covers: []string{"Pos"}, weak: true}},
	})
	// 使うテストファイルは go list から決めるので、本物を使う。
	c.f.list = memoList(realToolchain{}.listDeps)
	_, got := c.run()
	if len(got) == 0 {
		t.Fatal("ミュータントがありません")
	}
	for _, r := range got {
		if r.Status != Survived {
			t.Fatalf("1 回目: %s %s→%s が %v, want Survived(TestPos は何も確かめない)", r.Mutator, r.Original, r.Replacement, r.Status)
		}
	}
	// 使うほうの TestPos を、Pos を確かめるように書き換える。
	c.f.test("example.com/ct", "TestPos").weak = false
	c.edit("a_on_test.go", "func TestPos(t *testing.T) { _ = Pos(1) }", "func TestPos(t *testing.T) {\n\tif !Pos(1) || Pos(0) {\n\t\tt.Fatal(\"Pos\")\n\t}\n}")
	_, got = c.run()
	for _, r := range got {
		if r.Status != Killed || r.Reused {
			t.Errorf("TestPos を書き換えたあと: %s %s→%s が %v(使い回し %v), want 実行し直して Killed", r.Mutator, r.Original, r.Replacement, r.Status, r.Reused)
		}
	}
	c.edit("b_off_test.go", "t.Fatal(\"Pos\")", "t.Fatal(\"Pos!\")")
	_, got = c.run()
	for _, r := range got {
		if r.Status != Killed || !r.Reused {
			t.Errorf("外れる b_off_test.go を変えたあと: %s %s→%s が %v(使い回し %v), want 前回の Killed を使い回す", r.Mutator, r.Original, r.Replacement, r.Status, r.Reused)
		}
	}
}

// ignoredBrokenModule は、//go:build ignore の付いた、構文の壊れたテストファイルのあるモジュールです。ok には
// ふつうのテストもあり、only は壊れたファイルがただ 1 つの *_test.go です。
var ignoredBrokenModule = map[string]string{
	"go.mod":              "module example.com/ib\n\ngo 1.22\n",
	"ok/ok.go":            "package ok\n\nfunc Pos(x int) bool { return x > 0 }\n",
	"ok/ok_test.go":       "package ok\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) {\n\tif !Pos(1) || Pos(0) {\n\t\tt.Fatal(\"Pos\")\n\t}\n}\n",
	"ok/broken_test.go":   "//go:build ignore\n\npackage ok\n\nfunc broken( {\n",
	"only/only.go":        "package only\n\nfunc Neg(x int) bool { return x < 0 }\n",
	"only/broken_test.go": "//go:build ignore\n\npackage only\n\nfunc broken( {\n",
}

// TestRunIgnoredBrokenTestFile は、//go:build ignore の付いた壊れたテストファイルがあっても、実行全体が止まらないことを
// 確かめます(go test は通るのに、テストのハッシュを求めるときに読めずに止まっていた)。
// 前回の結果を使い回す 2 回目も見ます。
func TestRunIgnoredBrokenTestFile(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, ignoredBrokenModule, map[string][]*fakeTest{
		"example.com/ib/ok": {{name: "TestPos", covers: []string{"Pos"}}},
	})
	c.f.list = memoList(realToolchain{}.listDeps)
	for _, step := range []string{"1 回目", "2 回目(使い回す回)"} {
		rep, err := Run(context.Background(), c.config())
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		var ok, only int
		for _, r := range rep.Results {
			switch {
			case r.PkgPath == "example.com/ib/ok" && r.Status == Killed:
				ok++
			case r.PkgPath == "example.com/ib/only" && r.Status == NoCoverage:
				only++
			default:
				t.Errorf("%s: %s の %s %s→%s が %v", step, r.PkgPath, r.Mutator, r.Original, r.Replacement, r.Status)
			}
		}
		if ok == 0 || only == 0 {
			t.Errorf("%s: ok の Killed %d 個、only の NoCoverage %d 個; want どちらも 1 個以上", step, ok, only)
		}
	}
}

// TestRunConstrainedWarningSince は、--since のとき、テストファイルがすべてビルド制約で外れる警告を、変更と交差する
// ミュータントのあるパッケージにだけ出すことを確かめます(--since で
// 絞る前のミュータントで決めていたので、変更していないパッケージにも毎回出していた)。--since なしでは出します。
func TestRunConstrainedWarningSince(t *testing.T) {
	parallelRun(t)
	c := fakeSinceRepo(t) // sample.go の IsAdult の行を変えた
	// タグの付いたテストしかないパッケージを足してコミットする(変更には入らない)。
	writeModule(t, c.dir, map[string]string{
		"integ/integ.go":  "package integ\n\nfunc Neg(x int) bool { return x < 0 }\n",
		"integ/x_test.go": "//go:build integration\n\npackage integ\n\nimport \"testing\"\n\nfunc TestNeg(t *testing.T) {}\n",
	})
	for _, args := range [][]string{{"add", "integ"}, {"commit", "-q", "-m", "integ"}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=gomutator-test", "-c", "user.email=test@example.invalid",
			"-c", "core.autocrlf=false", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = c.dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	c.f.list = memoList(realToolchain{}.listDeps)
	warning := "example.com/sample/integ のテストファイルは、今のビルドの設定(GOFLAGS の -tags、GOOS など)ですべて外れるので、テストのないパッケージとして判定します(タグの付いたテストを使うなら、GOFLAGS=-tags=… を付けて実行してください)"
	if rep := c.since("HEAD"); slices.Contains(rep.Warnings, warning) {
		t.Errorf("--since(integ は変えていない): 警告 = %q, want integ の警告なし", rep.Warnings)
	}
	if rep, _ := c.run(); !slices.Contains(rep.Warnings, warning) {
		t.Errorf("--since なし: 警告 = %q, want %q を含む", rep.Warnings, warning)
	}
}
