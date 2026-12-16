package runner

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/mutators"
)

func TestFileExcluder(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"gen":    filepath.Join(dir, "a_gen.go"),
		"legacy": filepath.Join(dir, "internal", "legacy", "x.go"),
		"deep":   filepath.Join(dir, "internal", "legacy", "sub", "y.go"),
		"main":   filepath.Join(dir, "cmd", "tool", "main.go"),
		"root":   filepath.Join(dir, "main.go"),
		"mock":   filepath.Join(dir, "pkg", "mock_store.go"),
		"out":    filepath.Join(filepath.Dir(dir), "other", "z_gen.go"), // outside dir (only file name patterns match)
	}
	for _, c := range []struct {
		pattern string
		want    []string
	}{
		{"*_gen.go", []string{"gen", "out"}},
		{"internal/legacy/", []string{"deep", "legacy"}},
		{"internal/legacy/**", []string{"deep", "legacy"}},
		{"internal/legacy/*.go", []string{"legacy"}},
		{"cmd/**/main.go", []string{"main"}},
		{"**/mock_*.go", []string{"mock"}},
		{"./pkg/mock_*.go", []string{"mock"}},
		{"**", []string{"deep", "gen", "legacy", "main", "mock", "out", "root"}}, // contains no /, so it is compared with file names
		{"x.go", []string{"legacy"}},
		{"main.go", []string{"main", "root"}},
		{"./main.go", []string{"root"}}, // with ./, it is a path relative to the current directory
		{"./*.go", []string{"gen", "root"}},
		{"./", []string{"deep", "gen", "legacy", "main", "mock", "root"}},
	} {
		ex, err := newFileExcluder(dir, []string{c.pattern})
		if err != nil {
			t.Fatalf("%s: %v", c.pattern, err)
		}
		var got []string
		for name, path := range files {
			if ex.match(path) {
				got = append(got, name)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: 合うファイル = %v, want %v", c.pattern, got, c.want)
		}
	}
	if runtime.GOOS == "windows" {
		// On Windows, \ is also read as a separator.
		ex, err := newFileExcluder(dir, []string{`internal\legacy\*.go`})
		if err != nil || !ex.match(files["legacy"]) {
			t.Errorf(`internal\legacy\*.go が合いません(エラー %v)`, err)
		}
	}
	for _, bad := range []string{"", "[", "../x.go", "a/../b.go", "/abs/x.go", filepath.Join(dir, "a.go")} {
		if _, err := newFileExcluder(dir, []string{bad}); err == nil {
			t.Errorf("%q をエラーにしません", bad)
		}
	}

	// Patterns that matched nothing are reported.
	ex, err := newFileExcluder(dir, []string{"*_gen.go", "nothing_*.go"})
	if err != nil {
		t.Fatal(err)
	}
	ex.match(files["gen"])
	ex.match(files["mock"])
	if got := ex.unused(); len(got) != 1 || !strings.Contains(got[0], "--exclude-files のパターン nothing_*.go に当たるファイルがありません") {
		t.Errorf("知らせ = %q", got)
	}
	if ex, _ := newFileExcluder(dir, nil); ex != nil {
		t.Error("パターンがないのに nil ではありません")
	}
}

// excludeModule is a module for testing file exclusion (two files in ex, one in sub).
var excludeModule = map[string]string{
	"go.mod":        "module example.com/ex\n\ngo 1.22\n",
	"a.go":          "package ex\n\nfunc IsAdult(age int) bool { return age >= 18 }\n",
	"b.go":          "package ex\n\nfunc IsChild(age int) bool { return age < 13 }\n",
	"a_test.go":     "package ex\n\nimport \"testing\"\n\nfunc TestAge(t *testing.T) {}\n",
	"sub/c.go":      "package sub\n\nfunc Positive(x int) bool { return x > 0 }\n",
	"sub/c_test.go": "package sub\n\nimport \"testing\"\n\nfunc TestPositive(t *testing.T) {}\n",
}

func excludeWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{
		"example.com/ex":     {{name: "TestAge", covers: []string{"IsAdult", "IsChild"}, survive: []string{"IsAdult >=→>"}}},
		"example.com/ex/sub": {{name: "TestPositive", covers: []string{"Positive"}}},
	}
}

// TestRunExcludeFiles checks that the mutants of files excluded with --exclude-files are not
// created and do not appear in the results, and how exclusion interacts with the cache. Exclusions
// are not part of the key, and nothing is merged. A run that excludes some of the files of a
// package saves the entries of that package with only the evaluated ones, so after the exclusion is
// removed, only the mutants that were excluded are evaluated in stage 2. A run that excludes all
// files of a package does not touch the entries of that package, so after the exclusion is removed,
// they are reused in stage 1.
func TestRunExcludeFiles(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, excludeModule, excludeWorld())
	run := func(patterns ...string) (*Report, map[string]MutantResult) {
		t.Helper()
		cfg := c.config()
		cfg.Mutators = nil // narrowing with --mutators would cause a merge by itself, so run every mutator
		cfg.ExcludeFiles = patterns
		return c.runConfig(cfg)
	}
	files := func(got map[string]MutantResult) []string {
		var out []string
		for _, r := range got {
			if name := filepath.ToSlash(r.Pos.Filename); !slices.Contains(out, name[strings.LastIndex(name, "/")+1:]) {
				out = append(out, name[strings.LastIndex(name, "/")+1:])
			}
		}
		slices.Sort(out)
		return out
	}

	// IsAdult, IsChild and Positive each have 5 ROR and 1 ZERO.
	rep, first := run()
	if len(first) != 18 || rep.Builds != 2 {
		t.Fatalf("1 回目: 結果 %d 個、ビルド %d 回; want 18 と 2", len(first), rep.Builds)
	}

	if rep.ExcludedFiles != 0 || rep.ExcludedMutants != 0 {
		t.Errorf("1 回目: 除外したファイル %d 個、ミュータント %d 個; want 0 と 0", rep.ExcludedFiles, rep.ExcludedMutants)
	}

	rep, got := run("b.go")
	if f := files(got); !slices.Equal(f, []string{"a.go", "c.go"}) || rep.Total != 12 || rep.Builds != 0 || rep.Reused != 12 {
		t.Errorf("b.go を除外: ファイル %v、全体 %d、ビルド %d、使い回し %d; want [a.go c.go]、12、0、12", f, rep.Total, rep.Builds, rep.Reused)
	}
	// The excluded ones are not in the results, but Report counts them.
	if rep.ExcludedFiles != 1 || rep.ExcludedMutants != 6 {
		t.Errorf("b.go を除外: 除外したファイル %d 個、ミュータント %d 個; want 1 と 6", rep.ExcludedFiles, rep.ExcludedMutants)
	}
	if len(rep.Warnings) != 0 {
		t.Errorf("b.go を除外: 警告 %q", rep.Warnings)
	}

	// After the exclusion is removed, only the mutants of b.go are evaluated (because the entries
	// were not merged).
	rep, got = run()
	sameStatus(t, "除外を外した", first, got)
	if rep.Builds != 1 || rep.Reused != 12 {
		t.Errorf("除外を外した: ビルド %d、使い回し %d; want 1 と 12(b.go の 6 個だけを判定)", rep.Builds, rep.Reused)
	}

	// Excluding all files of a package does not touch the entries of that package.
	rep, got = run("sub/")
	if f := files(got); !slices.Equal(f, []string{"a.go", "b.go"}) || rep.Builds != 0 {
		t.Errorf("sub/ を除外: ファイル %v、ビルド %d; want [a.go b.go] と 0", f, rep.Builds)
	}
	if rep.ExcludedFiles != 1 || rep.ExcludedMutants != 6 {
		t.Errorf("sub/ を除外: 除外したファイル %d 個、ミュータント %d 個; want 1 と 6", rep.ExcludedFiles, rep.ExcludedMutants)
	}
	rep, got = run()
	sameStatus(t, "sub/ の除外を外した", first, got)
	if rep.Builds != 0 || rep.Reused != 18 {
		t.Errorf("sub/ の除外を外した: ビルド %d、使い回し %d; want 0 と 18", rep.Builds, rep.Reused)
	}

	// A pattern that matches nothing causes a warning.
	rep, _ = run("nothing_*.go", "b.go")
	if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "nothing_*.go") {
		t.Errorf("当たらないパターン: 警告 %q", rep.Warnings)
	}

	// A dry run excludes files in the same way.
	cfg := c.config()
	cfg.Mutators, cfg.ExcludeFiles, cfg.DryRun = nil, []string{"b.go"}, true
	rep, got = c.runConfig(cfg)
	if f := files(got); !slices.Equal(f, []string{"a.go", "c.go"}) || rep.Count(Pending) != 12 {
		t.Errorf("dry-run: ファイル %v、Pending %d; want [a.go c.go] と 12", f, rep.Count(Pending))
	}
	if rep.ExcludedFiles != 1 || rep.ExcludedMutants != 6 {
		t.Errorf("dry-run: 除外したファイル %d 個、ミュータント %d 個; want 1 と 6", rep.ExcludedFiles, rep.ExcludedMutants)
	}

	// An invalid pattern is an error.
	cfg = c.config()
	cfg.ExcludeFiles = []string{"../x.go"}
	if _, err := Run(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "--exclude-files") {
		t.Errorf("誤ったパターン: エラー %v", err)
	}
}

// TestRunSkipCalls checks that STMT on calls skipped with --skip-calls is not evaluated but
// reported as Ignored together with the callee, and how this interacts with the cache (it is not
// part of the key, and nothing is merged).
func TestRunSkipCalls(t *testing.T) {
	parallelRun(t)
	module := map[string]string{
		"go.mod": "module example.com/sk\n\ngo 1.22\n",
		"a.go": `package sk

import "log"

var count int

func Hello(name string) string {
	log.Println("hello", name)
	count++
	return "hello " + name
}
`,
		"a_test.go": "package sk\n\nimport \"testing\"\n\nfunc TestHello(t *testing.T) {}\n",
	}
	c := newFakeEnv(t, module, map[string][]*fakeTest{"example.com/sk": {{name: "TestHello", covers: []string{"Hello"}}}})
	run := func(skip []string) (*Report, map[string]MutantResult) {
		t.Helper()
		cfg := c.config()
		cfg.Mutators = nil
		cfg.SkipCalls = skip
		return c.runConfig(cfg)
	}
	// stmts returns the lines of the evaluated STMT mutants. skipped returns the lines and callees
	// of the statements skipped with --skip-calls (Ignored).
	stmts := func(got map[string]MutantResult) []int {
		var lines []int
		for _, r := range got {
			if r.Mutator == mutators.StmtName && r.Status != Ignored {
				lines = append(lines, r.Pos.Line)
			}
		}
		slices.Sort(lines)
		return lines
	}
	skipped := func(got map[string]MutantResult) []string {
		var out []string
		for _, r := range got {
			if r.Status == Ignored {
				out = append(out, fmt.Sprintf("%d:%s:%s", r.Pos.Line, r.SkippedCall, r.Reason))
			}
		}
		slices.Sort(out)
		return out
	}

	rep, first := run(mutators.DefaultSkipCalls)
	if l, s := stmts(first), skipped(first); !slices.Equal(l, []int{9}) || !slices.Equal(s, []string{"8:log.Println:"}) {
		t.Fatalf("既定: STMT の行 %v、外した呼び出し %q; want [9] と 8 行の log.Println", l, s)
	}
	// Without skipping, only STMT on log.Println is evaluated.
	rep, got := run(nil)
	if l := stmts(got); !slices.Equal(l, []int{8, 9}) || len(skipped(got)) != 0 || rep.Builds != 1 || rep.Reused != len(first)-1 {
		t.Errorf("外さない: STMT の行 %v、外した呼び出し %q、ビルド %d、使い回し %d; want [8 9]、なし、1、%d", l, skipped(got), rep.Builds, rep.Reused, len(first)-1)
	}
	// Back at the default, results are reused in stage 1 (Ignored for the skipped statements is not
	// read from the cache, but determined from the source every time).
	rep, got = run(mutators.DefaultSkipCalls)
	sameStatus(t, "既定に戻した", first, got)
	if rep.Builds != 0 || !slices.Equal(skipped(got), []string{"8:log.Println:"}) {
		t.Errorf("既定に戻した: ビルド %d、外した呼び出し %q; want 0 と 8 行の log.Println", rep.Builds, skipped(got))
	}

	cfg := c.config()
	cfg.SkipCalls = []string{"fmt.Print["}
	if _, err := Run(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "--skip-calls") {
		t.Errorf("誤ったパターン: エラー %v", err)
	}
}

// TestRunSkipCallsUnused checks that --skip-calls patterns that matched no call statement (except
// those in the default list) cause a warning. A run that creates no STMT mutants (left out with
// --mutators) does not report them, because it has not checked whether they match. The warnings are
// determined from the source every time, and also appear in runs that reuse results in stage 1.
func TestRunSkipCallsUnused(t *testing.T) {
	parallelRun(t)
	module := map[string]string{
		"go.mod":    "module example.com/sk\n\ngo 1.22\n",
		"a.go":      "package sk\n\nimport \"log\"\n\nfunc Hello(name string) string {\n\tlog.Println(\"hello\", name)\n\treturn \"hello \" + name\n}\n",
		"a_test.go": "package sk\n\nimport \"testing\"\n\nfunc TestHello(t *testing.T) {}\n",
	}
	c := newFakeEnv(t, module, map[string][]*fakeTest{"example.com/sk": {{name: "TestHello", covers: []string{"Hello"}}}})
	cfg := c.config()
	cfg.Mutators = nil
	cfg.SkipCalls = append(slices.Clone(mutators.DefaultSkipCalls), "log.Println", "example.com/metrics.Inc")
	want := []string{"--skip-calls のパターン example.com/metrics.Inc は、どの呼び出しの文にも合いませんでした(書き誤りか、いらなくなったパターンかもしれません。パッケージはパスで、メソッドは 型.名前 で書きます)"}
	for _, name := range []string{"初回", "使い回す回"} {
		rep, _ := c.runConfig(cfg)
		if !slices.Equal(rep.Warnings, want) {
			t.Errorf("%s: 警告 %q, want %q", name, rep.Warnings, want)
		}
	}
	cfg.Mutators = []string{mutators.RORName, mutators.AORName}
	if rep, _ := c.runConfig(cfg); len(rep.Warnings) != 0 {
		t.Errorf("STMT を作らない回: 警告 %q, want なし", rep.Warnings)
	}
}

// TestRunExcludeFilesSince checks that, with --since, only excluded files and mutants that overlap
// the changes are counted (in line with how the evaluated and the ignored mutants are selected).
// git is real.
func TestRunExcludeFilesSince(t *testing.T) {
	parallelRun(t)
	c := fakeSinceRepo(t) // the IsAdult line is changed
	for _, dry := range []bool{false, true} {
		cfg := c.config()
		cfg.DryRun, cfg.Since, cfg.ExcludeFiles = dry, "HEAD", []string{"sample.go"}
		rep, got := c.runConfig(cfg)
		if len(got) != 0 || rep.ExcludedFiles != 1 || rep.ExcludedMutants != 5 {
			t.Errorf("dry-run %v: 結果 %d 個、除外したファイル %d 個、ミュータント %d 個; want 0、1、5", dry, len(got), rep.ExcludedFiles, rep.ExcludedMutants)
		}
	}
}
