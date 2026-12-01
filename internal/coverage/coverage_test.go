package coverage

import (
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
		t.Errorf("ParseProfile = %+v, 2 つ目は %+v のはず", got, want)
	}
	// Windows の絶対パスにはコロンが含まれる。
	got = mustParse(t, "mode: set\nC:\\src\\a.go:1.2,3.4 5 6\n")
	if len(got) != 1 || got[0].File != `C:\src\a.go` || got[0].Count != 6 {
		t.Errorf("絶対パスの行 = %+v", got)
	}
	if _, err := ParseProfile(strings.NewReader("mode: set\nbroken line\n")); err == nil {
		t.Error("壊れた行でエラーにならない")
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
		{"A と C が通る", file, 8, 7, []string{"TestA", "TestC"}, true},
		{"ブロックの始まり", file, 8, 2, []string{"TestA", "TestC"}, true},
		{"ブロックの終わり", file, 10, 1, []string{"TestA", "TestC"}, true},
		{"複数行のブロックの途中", file, 9, 50, []string{"TestA", "TestC"}, true},
		{"B だけが通る", file, 19, 13, []string{"TestB"}, true},
		{"ブロックの手前", file, 8, 1, nil, false},
		{"どのブロックにも入らない", file, 30, 1, nil, false},
		{"別のファイル", filepath.Join("C:", "work", "sample", "other.go"), 8, 7, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, known := m.TestsFor("example.com/sample", tt.file, tt.line, tt.col)
			if !slices.Equal(got, tt.want) || known != tt.wantKnown {
				t.Errorf("TestsFor = %v, %v; want %v, %v", got, known, tt.want, tt.wantKnown)
			}
		})
	}
	// -coverpkg に複数のパッケージを渡したマップでは、同じ名前のファイルでも、別のパッケージのブロックとは照合しない。
	if got, known := m.TestsFor("example.com/other", file, 8, 7); got != nil || known {
		t.Errorf("別のパッケージ: TestsFor = %v, %v; want [], false", got, known)
	}
}

func TestTestsForNoTestCovers(t *testing.T) {
	// どのテストも通らないブロックにある位置は、known が true で、テストは空になる。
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
		t.Errorf("同じ絶対パスが一致しない")
	}
	if runtime.GOOS == "windows" && !sameFile("example.com/p", `c:\work\A.go`, abs) {
		t.Errorf("Windows では大文字と小文字を区別しないはず")
	}
	if sameFile("example.com/p", "example.com/q/a.go", abs) {
		t.Errorf("別のパッケージのファイルと一致した")
	}
}

func TestParseTestList(t *testing.T) {
	out := "TestA\r\nBenchmarkB\nExampleC\nFuzzD\nTestMain が書いた行\nok  \texample.com/x\t0.1s\nTest_日本語\n"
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
			t.Errorf("%s に一致するか = %v, want %v", name, !want, want)
		}
	}
}
