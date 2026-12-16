package coverage

import (
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const profA = `mode: set
example.com/sample/sample.go:8.2,8.12 1 1
example.com/sample/sample.go:9.3,10.1 1 1
example.com/sample/sample.go:19.2,20.1 1 0
`

const profB = `mode: set
example.com/sample/sample.go:8.2,8.12 1 0
example.com/sample/sample.go:9.3,10.1 1 0
example.com/sample/sample.go:19.2,20.1 1 1
`

func mustParse(t *testing.T, s string) []Block {
	t.Helper()
	b, err := ParseProfile(strings.NewReader(s))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseProfile(t *testing.T) {
	got := mustParse(t, profA)
	want := Block{File: "example.com/sample/sample.go", StartLine: 9, StartCol: 3, EndLine: 10, EndCol: 1, NumStmt: 1, Count: 1}
	if len(got) != 3 || got[1] != want {
		t.Errorf("ParseProfile = %+v, want the second block to be %+v", got, want)
	}
	// A Windows absolute path contains a colon.
	got = mustParse(t, "mode: set\nC:\\src\\a.go:1.2,3.4 5 6\n")
	if len(got) != 1 || got[0].File != `C:\src\a.go` || got[0].Count != 6 {
		t.Errorf("line with an absolute path = %+v", got)
	}
	if _, err := ParseProfile(strings.NewReader("mode: set\nbroken line\n")); err == nil {
		t.Error("no error for a broken line")
	}
}

func TestTestsFor(t *testing.T) {
	m := NewMap([]string{"TestA", "TestB", "TestC"}, map[string][]Block{
		"TestA": mustParse(t, profA),
		"TestB": mustParse(t, profB),
		"TestC": mustParse(t, profA),
	})
	file := filepath.Join("C:", "work", "sample", "sample.go")
	tests := []struct {
		name      string
		file      string
		line, col int
		want      []string
		wantKnown bool
	}{
		{"covered by A and C", file, 8, 7, []string{"TestA", "TestC"}, true},
		{"start of a block", file, 8, 2, []string{"TestA", "TestC"}, true},
		{"end of a block", file, 10, 1, []string{"TestA", "TestC"}, true},
		{"middle of a multi-line block", file, 9, 50, []string{"TestA", "TestC"}, true},
		{"covered only by B", file, 19, 13, []string{"TestB"}, true},
		{"just before a block", file, 8, 1, nil, false},
		{"in no block", file, 30, 1, nil, false},
		{"another file", filepath.Join("C:", "work", "sample", "other.go"), 8, 7, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, known := m.TestsFor("example.com/sample", tt.file, tt.line, tt.col)
			if !slices.Equal(got, tt.want) || known != tt.wantKnown {
				t.Errorf("TestsFor = %v, %v; want %v, %v", got, known, tt.want, tt.wantKnown)
			}
		})
	}
	// In a map made with several packages in -coverpkg, a file does not match the blocks of another
	// package, even if the file names are the same.
	if got, known := m.TestsFor("example.com/other", file, 8, 7); got != nil || known {
		t.Errorf("another package: TestsFor = %v, %v; want [], false", got, known)
	}
}

func TestTestsForNoTestCovers(t *testing.T) {
	// For a position in a block that no test covers, known is true and the tests are empty.
	m := NewMap([]string{"TestA"}, map[string][]Block{"TestA": mustParse(t, profA)})
	got, known := m.TestsFor("example.com/sample", "sample.go", 19, 13)
	if len(got) != 0 || !known {
		t.Errorf("TestsFor = %v, %v; want [], true", got, known)
	}
}

func TestSameFileAbsolute(t *testing.T) {
	abs := `C:\Work\a.go`
	if runtime.GOOS != "windows" {
		abs = "/work/a.go"
	}
	if !sameFile("example.com/p", abs, abs) {
		t.Errorf("identical absolute paths do not match")
	}
	if runtime.GOOS == "windows" && !sameFile("example.com/p", `c:\work\A.go`, abs) {
		t.Errorf("on Windows, paths must match regardless of case")
	}
	if sameFile("example.com/p", "example.com/q/a.go", abs) {
		t.Errorf("matched a file of another package")
	}
}

func TestParseTestList(t *testing.T) {
	out := "TestA\r\nBenchmarkB\nExampleC\nFuzzD\nTestMain wrote this line\nok  \texample.com/x\t0.1s\nTest_日本語\n"
	got := ParseTestList([]byte(out))
	want := []string{"TestA", "ExampleC", "FuzzD", "Test_日本語"}
	if !slices.Equal(got, want) {
		t.Errorf("ParseTestList = %q, want %q", got, want)
	}
}

func TestRunPattern(t *testing.T) {
	re := regexp.MustCompile(RunPattern([]string{"TestA", "TestB"}))
	for name, want := range map[string]bool{"TestA": true, "TestB": true, "TestAB": false, "XTestA": false} {
		if re.MatchString(name) != want {
			t.Errorf("%s matches = %v, want %v", name, !want, want)
		}
	}
}

// testsForScan computes the result of TestsFor without the lookup tables, by checking every block
// of the map with sameFile (for comparison with the table lookup).
func testsForScan(m *Map, pkgPath, file string, line, col int) (tests []string, known bool) {
	seen := map[string]bool{}
	for i, b := range m.blocks {
		if !sameFile(pkgPath, b.File, file) || !b.contains(line, col) {
			continue
		}
		known = true
		for _, t := range m.covered[i] {
			seen[t] = true
		}
	}
	for _, t := range m.Tests {
		if seen[t] {
			tests = append(tests, t)
		}
	}
	return tests, known
}

// TestTestsForMatchesScan checks that TestsFor gives the same answers as scanning all the blocks,
// on a map that mixes packages, files and absolute paths (on Windows, also paths that differ in
// case).
func TestTestsForMatchesScan(t *testing.T) {
	abs := func(parts ...string) string {
		if runtime.GOOS == "windows" {
			return `C:\Work\` + strings.Join(parts, `\`)
		}
		return "/work/" + strings.Join(parts, "/")
	}
	names := []string{
		"example.com/p/a.go", "example.com/p/b.go", "example.com/q/a.go", "example.com/p/sub/a.go",
		abs("p", "a.go"), abs("q", "a.go"),
	}
	if runtime.GOOS == "windows" {
		names = append(names, `c:\work\P\A.go`, `C:\Work\p\.\a.go`)
	}
	tests := []string{"TestA", "TestB", "TestC", "TestD"}
	profiles := map[string][]Block{}
	for ti, test := range tests {
		for ni, name := range names {
			for line := 1; line <= 6; line++ {
				// Vary slightly, per test and file, what is covered and the shape of the blocks.
				count := (ti + ni + line) % 3 % 2
				profiles[test] = append(profiles[test], Block{File: name, StartLine: line, StartCol: 2, EndLine: line + ni%2, EndCol: 10, NumStmt: 1, Count: count})
			}
		}
	}
	m := NewMap(tests, profiles)
	files := []string{abs("p", "a.go"), abs("p", "b.go"), abs("q", "a.go"), abs("p", "sub", "a.go"), abs("r", "a.go")}
	if runtime.GOOS == "windows" {
		files = append(files, `c:\WORK\p\a.go`)
	}
	n := 0
	for _, pkg := range []string{"example.com/p", "example.com/q", "example.com/p/sub", "example.com/r"} {
		for _, file := range files {
			for line := 0; line <= 8; line++ {
				for _, col := range []int{1, 2, 5, 10, 11} {
					got, gotKnown := m.TestsFor(pkg, file, line, col)
					want, wantKnown := testsForScan(m, pkg, file, line, col)
					if !slices.Equal(got, want) || gotKnown != wantKnown {
						t.Fatalf("TestsFor(%s, %s, %d, %d) = %v, %v; scanning all the blocks gives %v, %v", pkg, file, line, col, got, gotKnown, want, wantKnown)
					}
					if wantKnown {
						n++
					}
				}
			}
		}
	}
	if n == 0 {
		t.Fatal("no position is in a block (the test is set up wrong)")
	}
}

// BenchmarkTestsFor measures the time of one TestsFor lookup in a map with many blocks (as with
// --cross-package, where it holds the blocks of every linked package). If it scanned all the
// blocks, the time would grow in proportion to the number of files.
func BenchmarkTestsFor(b *testing.B) {
	for _, files := range []int{10, 1000} {
		profile := map[string][]Block{}
		for f := range files {
			name := fmt.Sprintf("example.com/p%d/f.go", f)
			for line := 1; line <= 60; line++ {
				profile["TestA"] = append(profile["TestA"], Block{File: name, StartLine: line, StartCol: 1, EndLine: line, EndCol: 80, NumStmt: 1, Count: line % 2})
			}
		}
		m := NewMap([]string{"TestA"}, profile)
		file := filepath.Join(b.TempDir(), "f.go")
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			for b.Loop() {
				m.TestsFor("example.com/p0", file, 31, 5)
			}
		})
	}
}
