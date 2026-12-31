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
	now := map[string]string{"TestA": "a1", "TestB": "b1"}
	both := []string{"TestA", "TestB"}
	// Evaluated with TestA, of which the contents have changed since, and TestB.
	killed := Entry{ScopeHash: "s", Status: "Killed", Tests: both, KilledBy: "TestB", TestHashes: map[string]string{"TestA": "a0", "TestB": "b1"}}
	survived := Entry{ScopeHash: "s", Status: "Survived", Tests: both, TestHashes: now}
	same := Plan{ScopeHash: "s", Tests: both, Alone: both, TestHashes: now}
	// Evaluated with all tests of p run together too.
	with := func(e Entry, paths ...string) Entry {
		e.Together, e.TestHashes = paths, now
		return e
	}
	plan := func(change func(*Plan)) Plan {
		p := same
		change(&p)
		return p
	}
	together := func(paths ...string) Plan { return plan(func(p *Plan) { p.Together = paths }) }
	tests := []struct {
		name string
		e    Entry
		p    Plan
		want bool
	}{
		{"Killed: same failing test (other tests may change)", killed, same, true},
		{"Killed: different ScopeHash", killed, plan(func(p *Plan) { p.ScopeHash = "x" }), false},
		{"Killed: the failing test changed", killed, plan(func(p *Plan) { p.TestHashes = map[string]string{"TestA": "a1", "TestB": "b2"} }), false},
		{"Killed: the failing test no longer covers the mutant", killed, plan(func(p *Plan) { p.Tests, p.Alone = []string{"TestA"}, []string{"TestA"} }), false},
		{"Killed: the failing test would not be run alone", killed, plan(func(p *Plan) { p.Alone, p.Together = []string{"TestA"}, []string{"p"} }), false},
		{"Killed: another test would not be run alone", killed, plan(func(p *Plan) { p.Alone, p.Together = []string{"TestB"}, []string{"p"} }), true},
		{"Killed: the failing test is gone", killed, plan(func(p *Plan) { p.TestHashes = map[string]string{"TestA": "a1"} }), false},
		{"Killed together: same", with(killed, "p"), together("p"), true},
		{"Killed together: the tests would not be run together", with(killed, "p"), same, false},
		{"Killed together: the tests of another package would be run together too", with(killed, "p"), together("p", "q"), false},
		{"Killed together: another test changed", with(killed, "p"), plan(func(p *Plan) {
			p.Together, p.TestHashes = []string{"p"}, map[string]string{"TestA": "a2", "TestB": "b1"}
		}), false},
		{"Killed together: a test was added", with(killed, "p"), plan(func(p *Plan) {
			p.Together, p.Tests, p.TestHashes = []string{"p"}, []string{"TestA", "TestB", "TestC"}, map[string]string{"TestA": "a1", "TestB": "b1", "TestC": "c1"}
		}), false},
		{"Survived: same", survived, plan(func(p *Plan) { p.Tests = []string{"TestB", "TestA"} }), true},
		{"Survived: a test was added", survived, plan(func(p *Plan) {
			p.Tests, p.TestHashes = []string{"TestA", "TestB", "TestC"}, map[string]string{"TestA": "a1", "TestB": "b1", "TestC": "c1"}
		}), false},
		{"Survived: the contents of a test changed", survived, plan(func(p *Plan) { p.TestHashes = map[string]string{"TestA": "a2", "TestB": "b1"} }), false},
		{"Survived: changed to all tests", survived, plan(func(p *Plan) { p.AllTests = true }), false},
		{"Survived: the tests would also be run together", survived, together("p"), false},
		{"Survived: the tests of another package would be run together", with(survived, "p"), together("q"), false},
		{"Survived: the tests are run together again", with(survived, "p", "q"), together("p", "q"), true},
		{"Killed: unknown failing test (same conditions as Survived)", Entry{ScopeHash: "s", Status: "Killed", Tests: both, TestHashes: now}, same, true},
		{"Killed: unknown failing test, and a test changed", Entry{ScopeHash: "s", Status: "Killed", Tests: both, TestHashes: map[string]string{"TestA": "a0", "TestB": "b1"}}, same, false},
		{"Timeout: the contents changed", Entry{ScopeHash: "s", Status: "Timeout", Tests: both, TestHashes: map[string]string{"TestA": "a0", "TestB": "b1"}, Limit: 1}, same, false},
		{"CompileError is not reused", Entry{ScopeHash: "s", Status: "CompileError"}, plan(func(p *Plan) { p.Tests, p.Alone = nil, nil }), false},
		{"NoCoverage is not reused", Entry{ScopeHash: "s", Status: "NoCoverage"}, plan(func(p *Plan) { p.Tests, p.Alone = nil, nil }), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.e.Reusable(tt.p); got != tt.want {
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
		t.Fatalf("got %d tests, want 3: %v", len(h0), h0)
	}

	// Changing only comments and blank lines changes nothing.
	write("// comment\n" + base + "\n\n")
	if h, all := hashes(); h["TestA"] != h0["TestA"] || all != all0 {
		t.Error("comments and blank lines changed the hashes")
	}

	// Changing a test function changes only that test.
	write(base[:len(base)-len("func TestB(t *testing.T) {}\n\nfunc Example_x() {\n\tfmt.Println(1)\n\t// Output: 1\n}\n")] +
		"func TestB(t *testing.T) { t.Log(1) }\n\nfunc Example_x() {\n\tfmt.Println(1)\n\t// Output: 1\n}\n")
	if h, _ := hashes(); h["TestA"] != h0["TestA"] || h["TestB"] == h0["TestB"] {
		t.Error("changing TestB must change only TestB")
	}

	// Changing the // Output: of an example changes that example.
	write(base[:len(base)-len("1\n}\n")] + "2\n}\n")
	if h, _ := hashes(); h["Example_x"] == h0["Example_x"] || h["TestA"] != h0["TestA"] {
		t.Error("changing the Output comment must change only Example_x")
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
		t.Error("changing f(xs...) to f(xs) in a test did not change the hash of TestV")
	}
	helper := func(dots string) string {
		return "package p\n\nimport \"testing\"\n\nfunc sum(xs ...any) int { return len(xs) }\n\n" +
			"func wrap(xs ...any) int { return sum(xs" + dots + ") }\n\nfunc TestW(t *testing.T) { _ = wrap(1) }\n"
	}
	write(helper("..."))
	hw, _ := hashes()
	write(helper(""))
	if h, _ := hashes(); h["TestW"] == hw["TestW"] {
		t.Error("changing f(xs...) to f(xs) in a helper did not change the hash of TestW")
	}

	// Changing a helper changes all tests.
	write(base)
	writeFile(t, filepath.Join(dir, "q_test.go"), "package p\n\nfunc other() {}\n")
	if h, _ := hashes(); h["TestA"] == h0["TestA"] || h["TestB"] == h0["TestB"] {
		t.Error("changing another declaration in the test files must change all tests")
	}
	os.Remove(filepath.Join(dir, "q_test.go"))

	// TestMain and helpers whose names start with Fuzz are not tests. Changing them changes all
	// tests.
	for name, src := range map[string]string{
		"TestMain":                  "package p\n\nimport \"testing\"\n\nfunc TestMain(m *testing.M) { m.Run() }\n",
		"TestMain changed":          "package p\n\nimport \"testing\"\n\nfunc TestMain(m *testing.M) { println(1); m.Run() }\n",
		"helper starting with Fuzz": "package p\n\nfunc FuzzyMatch(a string) bool { return a == \"\" }\n",
		"name starting with Test and a lowercase letter": "package p\n\nfunc Testing() int { return 1 }\n",
	} {
		writeFile(t, filepath.Join(dir, "q_test.go"), src)
		h, _ := hashes()
		if h["TestA"] == h0["TestA"] {
			t.Errorf("%s: the hash of TestA must change", name)
		}
		if len(h) != 3 {
			t.Errorf("%s: got %d tests, want 3 (it must not count as a test): %v", name, len(h), h)
		}
	}
	os.Remove(filepath.Join(dir, "q_test.go"))
	if h, _ := hashes(); h["TestA"] != h0["TestA"] {
		t.Error("removing q_test.go must restore the hash")
	}

	// Changing testdata changes all tests.
	writeFile(t, filepath.Join(dir, "testdata", "in.txt"), "x")
	if h, _ := hashes(); h["TestA"] == h0["TestA"] {
		t.Error("changing testdata must change the tests")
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
		t.Errorf("given the list %v %s, scanning the directory %v %s; want the same 2 tests", hl, al, hg, ag)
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
		t.Error("changing TestPos in the unused b_off_test.go changed the hash of TestPos")
	}
	writeFile(t, on, "//go:build !gm_off\n\npackage p\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) { t.Log(3) }\n")
	if h, _ := hashes(dir, list); h["TestPos"] == h0["TestPos"] {
		t.Error("changing TestPos in the used a_on_test.go did not change the hash of TestPos (b_off_test.go overwrites it)")
	}
	// With an empty list (every test file is excluded), nothing is read.
	if h, _ := hashes(dir, []string{}); len(h) != 0 {
		t.Errorf("empty list: got %v, want no tests", h)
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
		t.Error("scanning the directory: changing one of the two TestPos functions did not change the hash of TestPos")
	}
}

// TestEnvKeyTool checks that the previous results are not used when the gomutator executable changes.
func TestEnvKeyTool(t *testing.T) {
	tool, err := ToolID()
	if err != nil || tool == "" {
		t.Fatalf("ToolID = %q, %v", tool, err)
	}
	dir := t.TempDir()
	env := func(tool string) string {
		t.Helper()
		k, err := EnvKey(map[string]string{"GOVERSION": "go1.0"}, nil, "", "test", tool, false)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	mustSave(t, OpenSegments(dir, "", env(tool)), one(fpA, survived(fpA)))
	if OpenSegments(dir, "", env(tool)).Previous("p", fpA) == nil {
		t.Error("the previous results are gone although the executable is the same")
	}
	if got := OpenSegments(dir, "", env(tool+"x")).Previous("p", fpA); got != nil {
		t.Errorf("the previous results remain although the executable changed: %+v", got)
	}
}

// TestEnvKeyIsolateTests checks that the results of runs with and without --isolate-tests are kept apart.
func TestEnvKeyIsolateTests(t *testing.T) {
	var keys []string
	for _, isolate := range []bool{false, true, false} {
		k, err := EnvKey(map[string]string{"GOVERSION": "go1.0"}, nil, "", "test", "tool", isolate)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	if keys[0] == keys[1] || keys[0] != keys[2] {
		t.Errorf("keys without, with, and without the flag: %q; want only the second one to differ", keys)
	}
}

// TestEnvKeyCheckout checks that the key depends on the contents of go.mod, go.sum, and go.work and not
// on their paths, their line endings, or the order and number of the go.mod files.
func TestEnvKeyCheckout(t *testing.T) {
	// write creates a directory with files (name, contents, name, contents, …) and returns a function
	// that gives the path of a file in it.
	write := func(files ...string) func(name string) string {
		t.Helper()
		dir := t.TempDir()
		for i := 0; i < len(files); i += 2 {
			if err := os.WriteFile(filepath.Join(dir, files[i]), []byte(files[i+1]), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return func(name string) string { return filepath.Join(dir, name) }
	}
	env := func(goWork string, goMods ...string) string {
		t.Helper()
		// Like go env, GOWORK holds the path.
		k, err := EnvKey(map[string]string{"GOVERSION": "go1.0", "GOFLAGS": "", "GOWORK": goWork}, goMods, goWork, "test", "tool", false)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	const mod, sum, work = "module m\n\ngo 1.22\n", "x v1.0.0 h1:a=\n", "go 1.22\n\nuse .\n"
	a := write("go.mod", mod, "go.sum", sum, "go.work", work)
	same := write("go.mod", mod, "go.sum", sum, "go.work", work)
	crlf := write("go.mod", "module m\r\n\r\ngo 1.22\r\n", "go.sum", "x v1.0.0 h1:a=\r\n", "go.work", "go 1.22\r\n\r\nuse .\r\n")
	otherMod := write("go.mod", mod+"godebug panicnil=1\n", "go.sum", sum)
	otherSum := write("go.mod", mod, "go.sum", "x v1.0.0 h1:b=\n")
	noSum := write("go.mod", mod)
	otherWork := write("go.mod", mod, "go.sum", sum, "go.work", work+"godebug panicnil=1\n")
	modAsWork := write("go.work", mod)

	module, workspace := env("", a("go.mod")), env(a("go.work"))
	for _, tt := range []struct {
		name      string
		got, base string
		same      bool
	}{
		{"module in another directory", env("", same("go.mod")), module, true},
		{"module with CRLF", env("", crlf("go.mod")), module, true},
		{"the same module twice", env("", a("go.mod"), same("go.mod"), a("go.mod")), module, true},
		{"other go.mod", env("", otherMod("go.mod")), module, false},
		{"other go.sum", env("", otherSum("go.mod")), module, false},
		{"no go.sum", env("", noSum("go.mod")), module, false},
		{"one more module", env("", a("go.mod"), otherMod("go.mod")), module, false},
		{"other order of modules", env("", a("go.mod"), otherMod("go.mod"), noSum("go.mod")), env("", noSum("go.mod"), otherMod("go.mod"), same("go.mod")), true},
		{"workspace in another directory", env(same("go.work")), workspace, true},
		{"workspace with CRLF", env(crlf("go.work")), workspace, true},
		{"go.mod in a workspace", env(a("go.work"), otherMod("go.mod")), workspace, true},
		{"other go.work", env(otherWork("go.work")), workspace, false},
		{"workspace instead of a module", workspace, module, false},
		{"go.work with the contents of go.mod", env(modAsWork("go.work")), env("", noSum("go.mod")), false},
	} {
		if (tt.got == tt.base) != tt.same {
			t.Errorf("%s: same key = %t, want %t", tt.name, tt.got == tt.base, tt.same)
		}
	}

	// A directory cannot be read as a file.
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "go.sum"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, goWork string
		goMods       []string
	}{
		{"go.mod", "", []string{dir}},
		{"go.sum", "", []string{filepath.Join(dir, "go.mod")}},
		{"go.work", dir, nil},
	} {
		if k, err := EnvKey(nil, tt.goMods, tt.goWork, "test", "tool", false); err == nil {
			t.Errorf("unreadable %s: got the key %s, want an error", tt.name, k)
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
	broken := func() (string, error) { return "", errors.New("unreadable") }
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
		t.Error("release build: the value depends on the executable")
	}
	if _, err := toolID(r1, broken); err != nil {
		t.Errorf("release build: tried to read the executable: %v", err)
	}
	if id(r1, exeA) == id(release("v1.2.1", "h1:def="), exeA) {
		t.Error("different versions have the same value")
	}
	if id(r1, exeA) == id(&debug.BuildInfo{GoVersion: "go1.28.0", Main: r1.Main}, exeA) {
		t.Error("gomutator built with different Go versions has the same value")
	}
	for name, bi := range map[string]*debug.BuildInfo{
		"no build info":                    nil,
		"(devel)":                          release("(devel)", ""),
		"version from a tag without a sum": release("v0.9.0+dirty", ""),
	} {
		if id(bi, exeA) == id(bi, exeB) {
			t.Errorf("%s: different executables have the same value", name)
		}
		if _, err := toolID(bi, broken); err == nil {
			t.Errorf("%s: no error although the executable cannot be read", name)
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
	// A Timeout from --timeout 1s that evaluated the mutation site too often.
	hits := Entry{Status: "Timeout", Limit: time.Second, DefaultLimit: 8 * time.Second, HitLimit: true}
	tests := []struct {
		name    string
		e       Entry
		timeout time.Duration
		want    bool
	}{
		{"default to default: reused (fluctuations are not compared)", byDefault, 0, true},
		{"default to a shorter limit: reused", byDefault, time.Second, true},
		{"default to a longer limit: redone", byDefault, time.Minute, false},
		{"short to the same limit: reused", short, time.Second, true},
		{"short to default: redone", short, 0, false},
		{"short to a longer limit: redone", short, 2 * time.Second, false},
		{"long to default: reused", long, 0, true},
		{"limit of hits, then the same time limit: reused", hits, time.Second, true},
		{"limit of hits, then a shorter time limit: reused", hits, time.Millisecond, true},
		{"limit of hits, then default: redone", hits, 0, false},
		{"limit of hits, then a longer time limit: redone", hits, 2 * time.Second, false},
		{"Timeout without a recorded limit: redone", Entry{Status: "Timeout"}, 0, false},
		{"the limit is ignored unless the status is Timeout", Entry{Status: "Survived"}, time.Hour, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.e.WithinLimit(tt.timeout); got != tt.want {
				t.Errorf("WithinLimit(%v) = %v, want %v", tt.timeout, got, tt.want)
			}
		})
	}
	e := Entry{ScopeHash: "s", Status: "Timeout", Tests: []string{"TestA"}, TestHashes: map[string]string{"TestA": "a1"}, Limit: time.Second, DefaultLimit: 8 * time.Second}
	p := Plan{ScopeHash: "s", Tests: []string{"TestA"}, TestHashes: map[string]string{"TestA": "a1"}, Timeout: time.Second}
	byDefaultLimit := p
	byDefaultLimit.Timeout = 0
	if !e.Reusable(p) || e.Reusable(byDefaultLimit) {
		t.Error("Reusable does not check the limit")
	}
	e.HitLimit = true
	if !e.Reusable(p) || e.Reusable(byDefaultLimit) {
		t.Error("Reusable does not check the limit of a Timeout with HitLimit")
	}
	if byTime := short; !e.ReusableIn(false) || e.ReusableIn(true) || !byTime.ReusableIn(false) || !byTime.ReusableIn(true) {
		t.Error("only a Timeout with HitLimit depends on the recordings, which a run with --no-infection does not have")
	}
}
