package cache

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"
	"time"
)

func TestReusable(t *testing.T) {
	hashes := map[string]string{"TestA": "a1", "TestB": "b1"}
	killed := Entry{ScopeHash: "s", Status: "Killed", Tests: []string{"TestA", "TestB"}, KilledBy: "TestB", TestHashes: map[string]string{"TestA": "a0", "TestB": "b1"}}
	survived := Entry{ScopeHash: "s", Status: "Survived", Tests: []string{"TestA", "TestB"}, TestHashes: map[string]string{"TestA": "a1", "TestB": "b1"}}
	tests := []struct {
		name     string
		e        Entry
		scope    string
		tests    []string
		allTests bool
		hashes   map[string]string
		want     bool
	}{
		{"Killed: 失敗したテストが同じ(ほかのテストは変わってよい)", killed, "s", []string{"TestA", "TestB"}, false, hashes, true},
		{"Killed: ScopeHash が違う", killed, "x", []string{"TestA", "TestB"}, false, hashes, false},
		{"Killed: 失敗したテストが変わった", killed, "s", []string{"TestA", "TestB"}, false, map[string]string{"TestA": "a1", "TestB": "b2"}, false},
		{"Killed: 失敗したテストがもう通らない", killed, "s", []string{"TestA"}, false, hashes, false},
		{"Killed: 失敗したテストが消えた", killed, "s", []string{"TestA", "TestB"}, false, map[string]string{"TestA": "a1"}, false},
		{"Survived: 同じ", survived, "s", []string{"TestB", "TestA"}, false, hashes, true},
		{"Survived: テストが増えた", survived, "s", []string{"TestA", "TestB", "TestC"}, false, map[string]string{"TestA": "a1", "TestB": "b1", "TestC": "c1"}, false},
		{"Survived: テストの内容が変わった", survived, "s", []string{"TestA", "TestB"}, false, map[string]string{"TestA": "a2", "TestB": "b1"}, false},
		{"Survived: 全テストに変わった", survived, "s", []string{"TestA", "TestB"}, true, hashes, false},
		{"Killed: 失敗したテストがわからない(Survived と同じ条件)", Entry{ScopeHash: "s", Status: "Killed", Tests: []string{"TestA"}, TestHashes: map[string]string{"TestA": "a1"}}, "s", []string{"TestA"}, false, hashes, true},
		{"Timeout: 内容が変わった", Entry{ScopeHash: "s", Status: "Timeout", Tests: []string{"TestA"}, TestHashes: map[string]string{"TestA": "a0"}}, "s", []string{"TestA"}, false, hashes, false},
		{"CompileError は使わない", Entry{ScopeHash: "s", Status: "CompileError"}, "s", nil, false, hashes, false},
		{"NoCoverage は使わない", Entry{ScopeHash: "s", Status: "NoCoverage"}, "s", nil, false, hashes, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.e.Reusable(tt.scope, tt.tests, tt.allTests, tt.hashes, 0); got != tt.want {
				t.Errorf("Reusable = %v, want %v", got, tt.want)
			}
		})
	}
}

func writeFile(t *testing.T, path, src string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTestHashes(t *testing.T) {
	dir := t.TempDir()
	base := "package p\n\nimport (\n\t\"fmt\"\n\t\"testing\"\n)\n\nfunc helper() int { return 1 }\n\nfunc TestA(t *testing.T) { _ = helper() }\n\nfunc TestB(t *testing.T) {}\n\nfunc Example_x() {\n\tfmt.Println(1)\n\t// Output: 1\n}\n"
	write := func(src string) {
		writeFile(t, filepath.Join(dir, "p_test.go"), src)
	}
	hashes := func() (map[string]string, string) {
		t.Helper()
		h, all, err := TestHashes(dir, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		return h, all
	}
	write(base)
	h0, all0 := hashes()
	if len(h0) != 3 {
		t.Fatalf("テストの数 = %d, want 3: %v", len(h0), h0)
	}

	// Changing only comments and blank lines changes nothing.
	write("// コメント\n" + base + "\n\n")
	if h, all := hashes(); h["TestA"] != h0["TestA"] || all != all0 {
		t.Error("コメントと空白で変わりました")
	}

	// Changing a test function changes only that test.
	write(base[:len(base)-len("func TestB(t *testing.T) {}\n\nfunc Example_x() {\n\tfmt.Println(1)\n\t// Output: 1\n}\n")] +
		"func TestB(t *testing.T) { t.Log(1) }\n\nfunc Example_x() {\n\tfmt.Println(1)\n\t// Output: 1\n}\n")
	if h, _ := hashes(); h["TestA"] != h0["TestA"] || h["TestB"] == h0["TestB"] {
		t.Error("TestB の変更で、TestB だけが変わるはず")
	}

	// Changing the // Output: of an example changes that example.
	write(base[:len(base)-len("1\n}\n")] + "2\n}\n")
	if h, _ := hashes(); h["Example_x"] == h0["Example_x"] || h["TestA"] != h0["TestA"] {
		t.Error("Output のコメントの変更で、Example_x だけが変わるはず")
	}

	// A rewrite that shows up only in whether a position field is set still counts as a change
	// (f(xs...) and f(xs)).
	variadic := func(arg string) string {
		return "package p\n\nimport \"testing\"\n\nfunc sum(xs ...any) int { return len(xs) }\n\n" +
			"func TestV(t *testing.T) { _ = sum(" + arg + ") }\n"
	}
	write(variadic("[]any{1}..."))
	hv, _ := hashes()
	write(variadic("[]any{1}"))
	if h, _ := hashes(); h["TestV"] == hv["TestV"] {
		t.Error("テストの中の f(xs...) を f(xs) にしても、TestV のハッシュが変わりませんでした")
	}
	helper := func(dots string) string {
		return "package p\n\nimport \"testing\"\n\nfunc sum(xs ...any) int { return len(xs) }\n\n" +
			"func wrap(xs ...any) int { return sum(xs" + dots + ") }\n\nfunc TestW(t *testing.T) { _ = wrap(1) }\n"
	}
	write(helper("..."))
	hw, _ := hashes()
	write(helper(""))
	if h, _ := hashes(); h["TestW"] == hw["TestW"] {
		t.Error("ヘルパーの中の f(xs...) を f(xs) にしても、TestW のハッシュが変わりませんでした")
	}

	// Changing a helper changes all tests.
	write(base)
	writeFile(t, filepath.Join(dir, "q_test.go"), "package p\n\nfunc other() {}\n")
	if h, _ := hashes(); h["TestA"] == h0["TestA"] || h["TestB"] == h0["TestB"] {
		t.Error("テストファイルのほかの宣言の変更で、全部のテストが変わるはず")
	}
	os.Remove(filepath.Join(dir, "q_test.go"))

	// TestMain and helpers whose names start with Fuzz are not tests. Changing them changes all
	// tests.
	for name, src := range map[string]string{
		"TestMain":        "package p\n\nimport \"testing\"\n\nfunc TestMain(m *testing.M) { m.Run() }\n",
		"TestMain の変更":    "package p\n\nimport \"testing\"\n\nfunc TestMain(m *testing.M) { println(1); m.Run() }\n",
		"Fuzz で始まるヘルパー":   "package p\n\nfunc FuzzyMatch(a string) bool { return a == \"\" }\n",
		"Test で始まる小文字の名前": "package p\n\nfunc Testing() int { return 1 }\n",
	} {
		writeFile(t, filepath.Join(dir, "q_test.go"), src)
		h, _ := hashes()
		if h["TestA"] == h0["TestA"] {
			t.Errorf("%s: TestA のハッシュが変わるはず", name)
		}
		if len(h) != 3 {
			t.Errorf("%s: テストの数 = %d, want 3(テストとして数えないはず): %v", name, len(h), h)
		}
	}
	os.Remove(filepath.Join(dir, "q_test.go"))
	if h, _ := hashes(); h["TestA"] != h0["TestA"] {
		t.Error("q_test.go を消したら元に戻るはず")
	}

	// Changing testdata changes all tests.
	writeFile(t, filepath.Join(dir, "testdata", "in.txt"), "x")
	if h, _ := hashes(); h["TestA"] == h0["TestA"] {
		t.Error("testdata の変更で、テストが変わるはず")
	}
}

// TestTestHashesFiles checks that when the list of test files to read is given (TestGoFiles and
// XTestGoFiles of go list), only those files are read. A test of the same name in a file excluded
// by build constraints does not overwrite the hash, and a broken file with //go:build ignore does
// not cause an error. For a package without constraints, the hashes are the same whether the list
// is given or the directory is scanned (so the previous entries can be used as they are).
func TestTestHashesFiles(t *testing.T) {
	hashes := func(dir string, files []string) (map[string]string, string) {
		t.Helper()
		h, all, err := TestHashes(dir, files, "x")
		if err != nil {
			t.Fatal(err)
		}
		return h, all
	}

	// A package without constraints: the same as scanning the directory, whatever the order of the
	// list.
	plain := t.TempDir()
	writeFile(t, filepath.Join(plain, "p_test.go"), "package p\n\nimport \"testing\"\n\nfunc helper() {}\n\nfunc TestA(t *testing.T) { helper() }\n")
	writeFile(t, filepath.Join(plain, "q_test.go"), "package p_test\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n")
	hg, ag := hashes(plain, nil)
	hl, al := hashes(plain, []string{"q_test.go", "p_test.go"})
	if !maps.Equal(hg, hl) || ag != al || len(hg) != 2 {
		t.Errorf("一覧を渡したとき %v %s、ディレクトリで見たとき %v %s; want 同じ 2 個", hl, al, hg, ag)
	}

	dir := t.TempDir()
	on := filepath.Join(dir, "a_on_test.go")
	off := filepath.Join(dir, "b_off_test.go")
	writeFile(t, on, "//go:build !gm_off\n\npackage p\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) {}\n")
	writeFile(t, off, "//go:build gm_off\n\npackage p\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) { t.Log(1) }\n")
	writeFile(t, filepath.Join(dir, "broken_test.go"), "//go:build ignore\n\npackage p\n\nfunc broken( {\n")
	list := []string{"a_on_test.go"}
	h0, _ := hashes(dir, list)
	writeFile(t, off, "//go:build gm_off\n\npackage p\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) { t.Log(2) }\n")
	if h, _ := hashes(dir, list); h["TestPos"] != h0["TestPos"] {
		t.Error("使わない b_off_test.go の TestPos を変えたら、TestPos のハッシュが変わりました")
	}
	writeFile(t, on, "//go:build !gm_off\n\npackage p\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) { t.Log(3) }\n")
	if h, _ := hashes(dir, list); h["TestPos"] == h0["TestPos"] {
		t.Error("使う a_on_test.go の TestPos を変えても、TestPos のハッシュが変わりませんでした(b_off_test.go に上書きされる)")
	}
	// With an empty list (every test file is excluded), nothing is read.
	if h, _ := hashes(dir, []string{}); len(h) != 0 {
		t.Errorf("空の一覧で %v, want テストなし", h)
	}

	// Without a go list result (scanning the directory), names that start with _, which go always
	// ignores, are not read, and if two tests have the same name, changing either of them counts as
	// a change.
	if err := os.Rename(filepath.Join(dir, "broken_test.go"), filepath.Join(dir, "_broken_test.go")); err != nil {
		t.Fatal(err)
	}
	g0, _ := hashes(dir, nil)
	writeFile(t, on, "//go:build !gm_off\n\npackage p\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) { t.Log(4) }\n")
	g1, _ := hashes(dir, nil)
	writeFile(t, off, "//go:build gm_off\n\npackage p\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) { t.Log(5) }\n")
	g2, _ := hashes(dir, nil)
	if g1["TestPos"] == g0["TestPos"] || g2["TestPos"] == g1["TestPos"] {
		t.Error("ディレクトリで見るとき、同じ名前の 2 つの TestPos のどちらかを変えても、TestPos のハッシュが変わりませんでした")
	}
}

func TestSaveLoad(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".gomutator")
	path := filepath.Join(dir, FileName)
	s := New("env1")
	s.Packages["p"] = &Package{Mutants: map[string]Entry{"k": {ScopeHash: "s", Status: "Survived"}}}
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	if got := Load(path, "env1"); got.Packages["p"] == nil || got.Packages["p"].Mutants["k"].Status != "Survived" {
		t.Errorf("読み直した中身が違います: %+v", got.Packages)
	}
	if got := Load(path, "env2"); len(got.Packages) != 0 {
		t.Errorf("env が違うのに中身が残っています")
	}
	if got := Load(filepath.Join(dir, "none.json"), "env1"); len(got.Packages) != 0 {
		t.Errorf("ないファイルから中身が出てきました")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != FileName && e.Name() != ".gitignore" {
			t.Errorf("余分なファイルがあります: %s", e.Name())
		}
	}
}

// TestEnvKeyTool checks that the snapshot is discarded when the gomutator executable changes.
func TestEnvKeyTool(t *testing.T) {
	tool, err := ToolID()
	if err != nil || tool == "" {
		t.Fatalf("ToolID = %q, %v", tool, err)
	}
	dir := t.TempDir()
	env := func(tool string) string {
		t.Helper()
		k, err := EnvKey(map[string]string{"GOVERSION": "go1.0"}, nil, "", "test", tool)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	path := filepath.Join(dir, ".gomutator", FileName)
	// The env keys are hashes, so which of them is larger depends on the executable. Saving and
	// loading are tried in both directions, to check that a different key discards the snapshot
	// whichever key is larger.
	a, b := env(tool), env(tool+"x")
	for _, c := range [][2]string{{a, b}, {b, a}} {
		s := New(c[0])
		s.Packages["p"] = &Package{Mutants: map[string]Entry{"k": {ScopeHash: "s", Status: "Survived"}}}
		if err := s.Save(path); err != nil {
			t.Fatal(err)
		}
		if got := Load(path, c[0]); got.Packages["p"] == nil {
			t.Error("同じ実行ファイルなのに、前回の結果が消えました")
		}
		if got := Load(path, c[1]); len(got.Packages) != 0 {
			t.Error("実行ファイルが変わったのに、前回の結果が残っています")
		}
	}
}

// TestToolID checks how the value that identifies gomutator is determined. A release build whose
// version and sum are known (go install …@version) is identified by them without reading the
// executable, so the value is the same wherever it is installed and on every machine. A development
// build without a sum (a local go build, which does get a version if there is a tag) is identified
// by the hash of the executable.
func TestToolID(t *testing.T) {
	exeA := func() (string, error) { return "aaaa", nil }
	exeB := func() (string, error) { return "bbbb", nil }
	broken := func() (string, error) { return "", errors.New("読めない") }
	release := func(version, sum string) *debug.BuildInfo {
		return &debug.BuildInfo{GoVersion: "go1.27.1", Main: debug.Module{Path: "github.com/ethiner/gomutator", Version: version, Sum: sum}}
	}
	id := func(bi *debug.BuildInfo, exe func() (string, error)) string {
		t.Helper()
		v, err := toolID(bi, exe)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	r1 := release("v1.2.0", "h1:abc=")
	if id(r1, exeA) != id(r1, exeB) {
		t.Error("リリース版なのに、実行ファイルによって値が変わりました")
	}
	if _, err := toolID(r1, broken); err != nil {
		t.Errorf("リリース版なのに、実行ファイルを読もうとしました: %v", err)
	}
	if id(r1, exeA) == id(release("v1.2.1", "h1:def="), exeA) {
		t.Error("版が違うのに同じ値になりました")
	}
	if id(r1, exeA) == id(&debug.BuildInfo{GoVersion: "go1.28.0", Main: r1.Main}, exeA) {
		t.Error("gomutator をビルドした Go が違うのに同じ値になりました")
	}
	for name, bi := range map[string]*debug.BuildInfo{
		"ビルド情報なし":        nil,
		"(devel)":        release("(devel)", ""),
		"タグからの版で sum なし": release("v0.9.0+dirty", ""),
	} {
		if id(bi, exeA) == id(bi, exeB) {
			t.Errorf("%s: 実行ファイルが違うのに同じ値になりました", name)
		}
		if _, err := toolID(bi, broken); err == nil {
			t.Errorf("%s: 実行ファイルを読めないのにエラーになりません", name)
		}
	}
}

func TestWithinLimit(t *testing.T) {
	// A Timeout from a run whose default limit was 8 seconds.
	byDefault := Entry{Status: "Timeout", Limit: 8 * time.Second, DefaultLimit: 8 * time.Second}
	// A Timeout from --timeout 1s (the default limit in that run was 8 seconds).
	short := Entry{Status: "Timeout", Limit: time.Second, DefaultLimit: 8 * time.Second}
	// A Timeout from --timeout 1m.
	long := Entry{Status: "Timeout", Limit: time.Minute, DefaultLimit: 8 * time.Second}
	tests := []struct {
		name    string
		e       Entry
		timeout time.Duration
		want    bool
	}{
		{"既定 → 既定は使い回す(揺れは比べない)", byDefault, 0, true},
		{"既定 → 短い指定は使い回す", byDefault, time.Second, true},
		{"既定 → 長い指定はやり直す", byDefault, time.Minute, false},
		{"短い指定 → 同じ指定は使い回す", short, time.Second, true},
		{"短い指定 → 既定はやり直す", short, 0, false},
		{"短い指定 → 長い指定はやり直す", short, 2 * time.Second, false},
		{"長い指定 → 既定は使い回す", long, 0, true},
		{"上限の記録のない Timeout はやり直す", Entry{Status: "Timeout"}, 0, false},
		{"Timeout でなければ上限を見ない", Entry{Status: "Survived"}, time.Hour, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.e.WithinLimit(tt.timeout); got != tt.want {
				t.Errorf("WithinLimit(%v) = %v, want %v", tt.timeout, got, tt.want)
			}
		})
	}
	e := Entry{ScopeHash: "s", Status: "Timeout", Tests: []string{"TestA"}, TestHashes: map[string]string{"TestA": "a1"}, Limit: time.Second, DefaultLimit: 8 * time.Second}
	hashes := map[string]string{"TestA": "a1"}
	if !e.Reusable("s", []string{"TestA"}, false, hashes, time.Second) || e.Reusable("s", []string{"TestA"}, false, hashes, 0) {
		t.Error("Reusable が上限を見ていません")
	}
}
