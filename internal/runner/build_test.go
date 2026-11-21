package runner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestBisect(t *testing.T) {
	items := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	tests := []struct {
		name string
		bad  []int
	}{
		{"原因なし", nil},
		{"1 つ", []int{6}},
		{"先頭と末尾", []int{0, 9}},
		{"複数", []int{2, 3, 7}},
		{"全部", items},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			ok := func(set []int) (bool, error) {
				calls++
				for _, x := range set {
					if slices.Contains(tt.bad, x) {
						return false, nil
					}
				}
				return true, nil
			}
			got, err := bisect(items, ok)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.bad) {
				t.Errorf("bisect = %v, want %v", got, tt.bad)
			}
			if calls > 2*len(items)+1 {
				t.Errorf("ビルドの回数 = %d、多すぎる", calls)
			}
		})
	}
}

func TestBisectInteraction(t *testing.T) {
	// 3 と 4 がそろったときだけ失敗する。半分ずつでは通るので、その範囲をまとめて返す。
	ok := func(set []int) (bool, error) {
		return !(slices.Contains(set, 3) && slices.Contains(set, 4)), nil
	}
	got, err := bisect([]int{0, 1, 2, 3, 4, 5, 6, 7}, ok)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, 3) || !slices.Contains(got, 4) {
		t.Errorf("bisect = %v, 3 と 4 を含むはず", got)
	}
}

func TestBisectError(t *testing.T) {
	want := errors.New("go がない")
	_, err := bisect([]int{1, 2}, func([]int) (bool, error) { return false, want })
	if !errors.Is(err, want) {
		t.Errorf("err = %v, want %v", err, want)
	}
}

func TestErrorLineRE(t *testing.T) {
	for line, want := range map[string]string{
		`..\..\gomutator-1\src\1\p0\f0_a.go:5:34: cannot use x`:     `..\..\gomutator-1\src\1\p0\f0_a.go`,
		`C:\Users\x\AppData\Local\Temp\f0_a.go:13:22: cannot use y`: `C:\Users\x\AppData\Local\Temp\f0_a.go`,
		`/tmp/gomutator-1/f0_a.go:1:2: z`:                           `/tmp/gomutator-1/f0_a.go`,
	} {
		m := errorLineRE.FindStringSubmatch(line)
		if m == nil || m[1] != want {
			t.Errorf("%q: %q, want %q", line, m, want)
		}
	}
	if errorLineRE.MatchString("# example.com/nb [example.com/nb.test]") {
		t.Error("見出しの行に一致した")
	}
}

// namedBoolModule は、比較の結果を名前付きの bool 型として使う場所を含むモジュールです。
// 11 行目には、包むとビルドできない比較(a == b)と、包める比較(a < b)が並んでいます。
var namedBoolModule = map[string]string{
	"go.mod": "module example.com/nb\n\ngo 1.22\n",
	"a.go": `package nb

type MyBool bool

func F(a, b int) MyBool { return a < b }

func G(a, b int) bool { return a < b }

func H(m MyBool) bool { return bool(m) }

func K(a, b int) bool { return H(a == b) || a < b }
`,
	"a_test.go": `package nb

import "testing"

func TestAll(t *testing.T) {
	if !G(1, 2) || G(2, 1) || G(2, 2) {
		t.Error("G")
	}
	if !F(1, 2) {
		t.Error("F")
	}
	if !K(1, 2) || K(2, 1) || !K(2, 2) {
		t.Error("K")
	}
}
`,
}

// runNamedBool は namedBoolModule を cfg で実行し、「行:元→置換」から判定への対応を返します。
func runNamedBool(t *testing.T, cfg Config) (*Report, map[string]MutantResult) {
	t.Helper()
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	dir := t.TempDir()
	writeModule(t, dir, namedBoolModule)
	cfg.Dir = dir
	rep, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]MutantResult{}
	for _, r := range rep.Results {
		got[key(r)] = r
	}
	return rep, got
}

// TestRunNamedBoolDefault は、1 段目の型検査で包めないとわかった比較を、埋め込まずに
// CompileError として報告し、ビルドは 1 回で済むことを確かめます。
func TestRunNamedBoolDefault(t *testing.T) {
	rep, got := runNamedBool(t, Config{Mutators: rorOnly})
	checkCompileErrors(t, rep, got, "比較の結果が MyBool 型として使われているので")
	if rep.Builds != 1 {
		t.Errorf("ビルドの回数 = %d, want 1(型検査で外すので、ビルドは失敗しない)", rep.Builds)
	}
	if rep.TestRuns != 10 {
		t.Errorf("ミュータントの実行 = %d 回, want 10(CompileError は実行しない)", rep.TestRuns)
	}
}

// checkCompileErrors は、F と K の a == b の比較だけが CompileError になったことを確かめます。
// ビルドの回数は呼び出し側で確かめます。
func checkCompileErrors(t *testing.T, rep *Report, got map[string]MutantResult, reason string) {
	t.Helper()
	if len(rep.Results) != 20 {
		t.Errorf("ミュータントの数 = %d, want 20(4 か所)", len(rep.Results))
	}
	if n := rep.Count(CompileError); n != 10 {
		t.Errorf("CompileError = %d, want 10(2 か所 × 5)", n)
	}
	for _, r := range rep.Results {
		bad := r.Pos.Line == 5 || (r.Pos.Line == 11 && r.Original == "==")
		if bad != (r.Status == CompileError) {
			t.Errorf("%s: %s, CompileError になるのは F と K の a == b だけのはず", key(r), r.Status)
		}
		if bad && !strings.Contains(r.Reason, reason) {
			t.Errorf("%s: 理由 = %q, %q を含むはず", key(r), r.Reason, reason)
		}
	}
	// 同じ行の包める比較は判定されている。
	if r := got["11:<→>"]; r.Status != Killed {
		t.Errorf("11:<→>: %s, want Killed", r.Status)
	}
	if r := got["7:<→<="]; r.Status != Killed {
		t.Errorf("7:<→<=: %s, want Killed", r.Status)
	}
}

// TestRunCompileErrorAttribute は、ビルドが失敗したら、エラーの位置から原因の比較を特定して外し、
// ビルドし直すことを確かめます。
func TestRunCompileErrorAttribute(t *testing.T) {
	rep, got := runNamedBool(t, Config{Mutators: rorOnly, noResultTypeCheck: true})
	checkCompileErrors(t, rep, got, "MyBool")
	// 2 か所とも 1 回目のエラーで見つかるので、ビルドは 2 回。
	if rep.Builds != 2 {
		t.Errorf("ビルドの回数 = %d, want 2", rep.Builds)
	}
}

// TestRunCompileErrorBisect は、位置で特定できないときに、二分探索で原因の比較を見つけることを確かめます。
func TestRunCompileErrorBisect(t *testing.T) {
	rep, got := runNamedBool(t, Config{Mutators: rorOnly, noResultTypeCheck: true, noAttribute: true})
	checkCompileErrors(t, rep, got, "二分探索")
	if rep.Builds < 3 {
		t.Errorf("ビルドの回数 = %d, 二分探索で 3 回以上のはず", rep.Builds)
	}
}

// TestRunCompileErrorNotMutant は、比較を埋め込まなくてもビルドが失敗するなら、探さずにエラーで止めることを確かめます。
func TestRunCompileErrorNotMutant(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	dir := t.TempDir()
	writeModule(t, dir, map[string]string{
		"go.mod": "module example.com/clash\n\ngo 1.22\n",
		"a.go":   "package clash\n\nfunc Less(a, b int) bool { return a < b }\n",
		// テストファイルの識別子がランタイムファイルと衝突する。
		"a_test.go": "package clash\n\nimport \"testing\"\n\nvar _gomutator_active = 1\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) {\n\t\tt.Fatal()\n\t}\n}\n",
	})
	_, err := Run(context.Background(), Config{Mutators: rorOnly, Dir: dir})
	if err == nil || !strings.Contains(err.Error(), "ランタイムファイル") {
		t.Fatalf("err = %v, 比較のせいでない失敗のエラーになるはず", err)
	}
}
