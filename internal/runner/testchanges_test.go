package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/diff"
)

// commitAll makes the module in dir a git repository, if it is not one yet, and commits all of its files.
func commitAll(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "-m", "commit"}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=gomutator-test", "-c", "user.email=test@example.invalid",
			"-c", "core.autocrlf=false", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// changesModule has every kind of file that changedTests looks at.
var changesModule = map[string]string{
	"foo.go": "package foo\n\nfunc F() int { return 1 }\n",
	"a_test.go": `// Copyright

//go:build !never

package foo

import "testing"

// helper is a helper.
func helper(t *testing.T) {
	t.Helper()
}

// TestA checks A.
func TestA(t *testing.T) {
	helper(t)
	t.Run("sub", func(t *testing.T) {
		t.Log("a1")
		t.Log("a2")
	})
}
func TestB(t *testing.T) {
	t.Log("b1")
	t.Log("b2")
}
func between() {}
func TestC(t *testing.T) {
	t.Log("c")
}

var limit = 3

func ExampleF() {
	// Output:
}

// A comment on its own.

func TestMain(m *testing.M) {
	m.Run()
}

func TestLast(t *testing.T) {
	t.Log(limit)
}
`,
	"x_test.go": `package foo_test

import "testing"

func TestX(t *testing.T) {
	t.Log("x")
}

func FuzzX(f *testing.F) {
	f.Log("fuzz")
}

func Testing(t *testing.T) {
	t.Log("not a test")
}
`,
	"excluded_test.go":   "//go:build never\n\npackage foo\n\nfunc other() int { return 1 }\n",
	"testdata/in.txt":    "in\n",
	"testdata/bin.dat":   "a\x00b",
	"fixtures/f.txt":     "f\n",
	"fixtures/gone.txt":  "g\n",
	"sub/s_test.go":      "package sub\n",
	"sub/testdata/a.txt": "a\n",
	"util/u.go":          "package util\n",
	"util/u_test.go":     "package util\n",
	"util/testdata/u":    "u\n",
	"README.md":          "readme\n",
}

// TestChangedTests checks which tests count as changed for each kind of change, with a real repository.
func TestChangedTests(t *testing.T) {
	const all = "all"
	replace := func(name, old, new string) func(*testing.T, string) {
		return func(t *testing.T, dir string) { editFile(t, dir, name, old, new) }
	}
	remove := func(name string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, filepath.FromSlash(name))); err != nil {
				t.Fatal(err)
			}
		}
	}
	add := func(name, src string) func(*testing.T, string) {
		return func(t *testing.T, dir string) { writeModule(t, dir, map[string]string{name: src}) }
	}
	const testB = "func TestB(t *testing.T) {\n\tt.Log(\"b1\")\n\tt.Log(\"b2\")\n}\n"
	const testLast = "\nfunc TestLast(t *testing.T) {\n\tt.Log(limit)\n}\n"
	for name, tt := range map[string]struct {
		change func(t *testing.T, dir string)
		want   string // names separated by spaces, or all
	}{
		"nothing":                      {func(*testing.T, string) {}, ""},
		"line in a test":               {replace("a_test.go", `"b1"`, `"b0"`), "TestB"},
		"line in a subtest":            {replace("a_test.go", `"a2"`, `"a0"`), "TestA"},
		"line in the external package": {replace("x_test.go", `"x"`, `"y"`), "TestX"},
		"line in a fuzz test":          {replace("x_test.go", `"fuzz"`, `"y"`), "FuzzX"},
		"output of an example":         {replace("a_test.go", "// Output:", "// Output: 1"), "ExampleF"},
		"line added to a test":         {replace("a_test.go", "\tt.Log(\"b1\")\n", "\tt.Log(\"b1\")\n\tt.Log(\"b1\")\n"), "TestB"},
		"first line deleted":           {replace("a_test.go", "\tt.Log(\"b1\")\n", ""), "TestB"},
		"last line deleted":            {replace("a_test.go", "\tt.Log(\"b2\")\n", ""), "TestB"},
		"only line deleted":            {replace("a_test.go", "\tt.Log(\"c\")\n", ""), "TestC"},
		"subtest deleted":              {replace("a_test.go", "\tt.Run(\"sub\", func(t *testing.T) {\n\t\tt.Log(\"a1\")\n\t\tt.Log(\"a2\")\n\t})\n", ""), "TestA"},
		"signature":                    {replace("a_test.go", "func TestB(t *testing.T) {", "func TestB(t  *testing.T) {"), "TestB"},
		"doc comment of a test":        {replace("a_test.go", "// TestA checks A.", "// TestA checks a."), "TestA"},
		"test added":                   {replace("a_test.go", "\nvar limit", "\nfunc TestNew(t *testing.T) {\n\tt.Log()\n}\n\nvar limit"), "TestNew"},
		"test added at the end":        {replace("a_test.go", testLast, testLast+"\nfunc TestNew(t *testing.T) {\n\tt.Log()\n}\n"), "TestNew"},
		"two tests":                    {replace("a_test.go", "\tt.Log(\"b2\")\n}\nfunc between() {}\nfunc TestC(t *testing.T) {\n\tt.Log(\"c\")", "\tt.Log(\"b3\")\n}\nfunc between() {}\nfunc TestC(t *testing.T) {\n\tt.Log(\"d\")"), "TestB TestC"},
		"test deleted between others":  {replace("a_test.go", testB, ""), all},
		"test deleted at the end":      {replace("a_test.go", testLast, ""), all},
		"test renamed":                 {replace("a_test.go", "func TestB(", "func TestB2("), all},
		"tests merged":                 {replace("a_test.go", "\t\tt.Log(\"a2\")\n\t})\n}\nfunc TestB(t *testing.T) {\n", "\t})\n"), all},
		"test commented out":           {replace("a_test.go", testB, "// "+strings.ReplaceAll(strings.TrimSpace(testB), "\n", "\n// ")+"\n"), all},
		"helper":                       {replace("a_test.go", "\tt.Helper()\n", "\tt.Helper()\n\tt.Log()\n"), all},
		"helper deleted between tests": {replace("a_test.go", "func between() {}\n", ""), all},
		"helper becomes a test":        {replace("a_test.go", "func between() {}\n", "func TestD(t *testing.T) {}\n"), all},
		"function named like a test":   {replace("x_test.go", `"not a test"`, `"no test"`), all},
		"TestMain":                     {replace("a_test.go", "\tm.Run()\n", "\tdefer m.Run()\n"), all},
		"variable":                     {replace("a_test.go", "var limit = 3", "var limit = 4"), all},
		"import":                       {replace("a_test.go", `import "testing"`, "import (\n\t\"testing\"\n\t\"time\"\n)"), all},
		"build constraint":             {replace("a_test.go", "!never", "!no"), all},
		"build constraint added":       {replace("x_test.go", "package foo_test", "//go:build !no\n\npackage foo_test"), all},
		"package clause":               {replace("x_test.go", "package foo_test", "package foo"), all},
		"embed directive":              {replace("a_test.go", "var limit", "//go:embed x\nvar limit"), all},
		"comment between declarations": {replace("a_test.go", "// A comment on its own.", "// Another one."), ""},
		"comment of a helper":          {replace("a_test.go", "// helper is a helper.", "// helper helps."), ""},
		"blank line":                   {replace("a_test.go", "\nvar limit", "\n\nvar limit"), ""},
		"file does not parse":          {replace("a_test.go", "\tt.Log(\"b1\")\n", "\tt.Log(\n"), all},
		"file deleted":                 {remove("x_test.go"), all},
		"file added":                   {add("new_test.go", "package foo\n\nimport \"testing\"\n\nfunc TestNew(t *testing.T) {}\n"), all},
		"file renamed":                 {func(t *testing.T, dir string) { rename(t, dir, "x_test.go", "y_test.go") }, all},
		"excluded file":                {replace("excluded_test.go", "return 1", "return 2"), ""},
		"constraint of excluded file":  {replace("excluded_test.go", "never", "no"), all},
		"excluded file deleted":        {remove("excluded_test.go"), all},
		"excluded file added":          {add("other_plan9_test.go", "package foo\n"), ""},
		"ignored file name":            {add("_x_test.go", "package foo\n"), ""},
		"testdata":                     {replace("testdata/in.txt", "in", "on"), all},
		"testdata binary":              {replace("testdata/bin.dat", "b", "c"), all},
		"testdata added":               {add("testdata/a/b/new.txt", ""), all},
		"testdata deleted":             {remove("testdata/in.txt"), all},
		"embedded file":                {replace("fixtures/f.txt", "f", "e"), all},
		"embedded file deleted":        {remove("fixtures/gone.txt"), all},
		"embedded file added":          {add("fixtures/deep/new.txt", "n"), all},
		"helper package":               {replace("util/u.go", "package util", "package util\n\nvar X int"), all},
		"helper package, file deleted": {remove("util/u.go"), all},
		"helper package, testdata":     {replace("util/testdata/u", "u", "v"), all},
		"test of the helper package":   {replace("util/u_test.go", "package util", "package util\n\nvar X int"), ""},
		"tests of a package below":     {replace("sub/s_test.go", "package sub", "package sub\n\nvar X int"), ""},
		"testdata of a package below":  {replace("sub/testdata/a.txt", "a", "b"), ""},
		"code":                         {replace("foo.go", "return 1", "return 2"), ""},
		"other file":                   {replace("README.md", "readme", "read me"), ""},
		"a test and a shared variable": {func(t *testing.T, dir string) {
			replace("a_test.go", `"b1"`, `"b0"`)(t, dir)
			replace("a_test.go", "= 3", "= 4")(t, dir)
		}, all},
		"tests of two files": {func(t *testing.T, dir string) {
			replace("a_test.go", `"b1"`, `"b0"`)(t, dir)
			replace("x_test.go", `"x"`, `"y"`)(t, dir)
		}, "TestB TestX"},
		"CRLF": {crlf("a_test.go", `"b1"`, `"b0"`), "TestB"},
		"line directive before the line": {func(t *testing.T, dir string) {
			replace("a_test.go", "\tt.Log(\"b1\")\n", "\t//line gen.y:1\n\tt.Log(\"b1\")\n")(t, dir)
		}, "TestB"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeModule(t, dir, changesModule)
			commitAll(t, dir)
			tt.change(t, dir)
			changes, err := diff.Changed(t.Context(), dir, "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			deps := depSums{
				local: map[string]*listedPkg{
					"example.com/foo": {Dir: dir, TestGoFiles: []string{"a_test.go"}, XTestGoFiles: []string{"x_test.go"},
						TestEmbedPatterns: []string{"all:fixtures"}},
					"example.com/foo/util": {Dir: filepath.Join(dir, "util"), GoFiles: []string{"u.go"}},
				},
				testOnly: map[string][]string{"example.com/foo": {"example.com/foo/util"}},
			}
			if _, err := os.Stat(filepath.Join(dir, "new_test.go")); err == nil {
				lp := deps.local["example.com/foo"]
				lp.TestGoFiles = append(lp.TestGoFiles, "new_test.go")
			}
			src := &testSource{path: "example.com/foo", dir: dir}
			c, err := changedTests(t.Context(), changes, src, deps)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for name := range c.tests {
				got = append(got, name)
			}
			slices.Sort(got)
			if have := strings.Join(got, " "); c.all != (tt.want == all) || !c.all && have != tt.want {
				t.Errorf("all %v, tests %q; want %q", c.all, have, tt.want)
			}
		})
	}
}

func rename(t *testing.T, dir, from, to string) {
	t.Helper()
	if err := os.Rename(filepath.Join(dir, from), filepath.Join(dir, to)); err != nil {
		t.Fatal(err)
	}
}

// crlf commits the file name with CRLF line endings and then replaces old with new in it.
func crlf(name, old, new string) func(*testing.T, string) {
	return func(t *testing.T, dir string) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		writeModule(t, dir, map[string]string{name: strings.ReplaceAll(string(b), "\n", "\r\n")})
		commitAll(t, dir)
		editFile(t, dir, name, old, new)
	}
}

// TestChangedTestsWithoutList checks that, without the output of go list, every test file counts as one in
// use, and testdata is still looked at.
func TestChangedTestsWithoutList(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeModule(t, dir, changesModule)
	commitAll(t, dir)
	find := func() testChange {
		t.Helper()
		changes, err := diff.Changed(t.Context(), dir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		c, err := changedTests(t.Context(), changes, &testSource{path: "example.com/foo", dir: dir}, depSums{})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	editFile(t, dir, "a_test.go", `"b1"`, `"b0"`)
	if c := find(); c.all || len(c.tests) != 1 || !c.tests["TestB"] {
		t.Errorf("one test: %+v", c)
	}
	editFile(t, dir, "excluded_test.go", "return 1", "return 2")
	if c := find(); !c.all {
		t.Errorf("file excluded by its constraints: %+v, want all", c)
	}
}

// TestEmbeds checks the patterns of go:embed directives.
func TestEmbeds(t *testing.T) {
	for _, tt := range []struct {
		patterns []string
		rel      string
		want     bool
	}{
		{nil, "a.txt", false},
		{[]string{"a.txt"}, "a.txt", true},
		{[]string{"b.txt", "*.txt"}, "a.txt", true},
		{[]string{"*.txt"}, "dir/a.txt", false},
		{[]string{"dir"}, "dir/deep/a.txt", true},
		{[]string{"all:dir"}, "dir/.hidden", true},
		{[]string{"dir/*.txt"}, "dir/a.txt", true},
		{[]string{"dir/*.txt"}, "dir/a.md", false},
		{[]string{"."}, "dir/a.md", true},
	} {
		if got := embeds(tt.patterns, tt.rel); got != tt.want {
			t.Errorf("embeds(%q, %q) = %v, want %v", tt.patterns, tt.rel, got, tt.want)
		}
	}
}

// TestTestChangesIncludes checks how the names in MutantResult.Tests are matched.
func TestTestChangesIncludes(t *testing.T) {
	c := testChanges{"example.com/p": {tests: map[string]bool{"TestA": true}}, "example.com/q": {all: true}}
	for _, tt := range []struct {
		pkg, test string
		want      bool
	}{
		{"example.com/p", "TestA", true},
		{"example.com/p", "TestB", false},
		{"example.com/r", "TestA", false},
		{"example.com/r", "example.com/p.TestA", true},
		{"example.com/r", "example.com/p.TestB", false},
		{"example.com/p", "example.com/q.TestB", true},
		{"example.com/q", "TestAny", true},
	} {
		if got := c.includes(tt.pkg, tt.test); got != tt.want {
			t.Errorf("includes(%q, %q) = %v, want %v", tt.pkg, tt.test, got, tt.want)
		}
	}
}
