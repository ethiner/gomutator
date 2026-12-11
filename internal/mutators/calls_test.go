package mutators

import (
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"
)

// fakeFunc は、パッケージ pkgPath の関数 name を作ります。recv が空でなければ、その名前の型(ptr ならそのポインター)の
// メソッドにします。
func fakeFunc(pkgPath, recv string, ptr bool, name string) *types.Func {
	pkg := types.NewPackage(pkgPath, pkgPath[strings.LastIndex(pkgPath, "/")+1:])
	var r *types.Var
	if recv != "" {
		var t types.Type = types.NewNamed(types.NewTypeName(token.NoPos, pkg, recv, nil), types.NewStruct(nil, nil), nil)
		if ptr {
			t = types.NewPointer(t)
		}
		r = types.NewVar(token.NoPos, pkg, "r", t)
	}
	return types.NewFunc(token.NoPos, pkg, name, types.NewSignatureType(r, nil, nil, nil, nil, false))
}

func TestSkipCallsDefault(t *testing.T) {
	m, err := NewCallMatcher(DefaultSkipCalls)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		f    *types.Func
		want bool
	}{
		// 標準出力への表示は、CLI の出力や Example で見る出力そのものなので、既定では外さない。
		{fakeFunc("fmt", "", false, "Println"), false},
		{fakeFunc("fmt", "", false, "Printf"), false},
		{fakeFunc("fmt", "", false, "Print"), false},
		{fakeFunc("fmt", "", false, "Fprintln"), false}, // 本当の出力(HTTP の応答など)
		{fakeFunc("fmt", "", false, "Sprintf"), false},
		{fakeFunc("log", "", false, "Printf"), true},
		{fakeFunc("log", "Logger", true, "Println"), true},
		{fakeFunc("log", "", false, "Fatal"), false}, // 止める。消すと制御の流れが変わる
		{fakeFunc("log", "", false, "Panicf"), false},
		{fakeFunc("log", "Logger", true, "Fatalf"), false},
		{fakeFunc("log", "", false, "SetOutput"), false},
		{fakeFunc("log/slog", "", false, "Info"), true},
		{fakeFunc("log/slog", "", false, "DebugContext"), true},
		{fakeFunc("log/slog", "", false, "Warn"), true},
		{fakeFunc("log/slog", "", false, "ErrorContext"), true},
		{fakeFunc("log/slog", "", false, "LogAttrs"), true},
		{fakeFunc("log/slog", "", false, "SetDefault"), false}, // 出力ではなく設定
		{fakeFunc("log/slog", "Logger", true, "InfoContext"), true},
		{fakeFunc("log/slog", "Logger", true, "Log"), true},
		{fakeFunc("example.com/log", "", false, "Printf"), false},
		{fakeFunc("example.com/p", "T", false, "Printf"), false},
	} {
		if got := m.Match(c.f); got != c.want {
			t.Errorf("%s: Match = %v, want %v", c.f.FullName(), got, c.want)
		}
	}
	// パッケージのない関数(エラーの Error メソッドなど)と nil には合わない。
	if m.Match(types.NewFunc(token.NoPos, nil, "Println", types.NewSignatureType(nil, nil, nil, nil, nil, false))) || m.Match(nil) {
		t.Error("パッケージのない関数か nil に合いました")
	}
}

// TestSkipCallsPatterns は、パターンの読み方(パッケージパスの全体か「パッケージパス.名前」、default と none)を確かめます。
func TestSkipCallsPatterns(t *testing.T) {
	for _, c := range []struct {
		in      []string
		want    []string // nil なら DefaultSkipCalls
		wantErr string
	}{
		{in: []string{"default"}},
		{in: []string{"none"}, want: []string{}},
		{in: []string{"default", "example.com/obs.Inc"}, want: append(slices.Clone(DefaultSkipCalls), "example.com/obs.Inc")},
		{in: []string{"example.com/obs.*", "example.com/obs.*"}, want: []string{"example.com/obs.*"}},
		{in: []string{"none", "fmt.Print*"}, wantErr: "none はほかと一緒に使えません"},
		{in: []string{""}, wantErr: "空のパターン"},
		{in: []string{"fmt.Print["}, wantErr: "パターンが正しくありません: fmt.Print["},
		{in: []string{".Printf"}, wantErr: "パターンが正しくありません: .Printf"},
		{in: []string{"*.Printf"}, wantErr: "パッケージパスには * などを使えません: *.Printf"},
	} {
		got, err := ExpandSkipCalls(c.in)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%q: エラー %v, want %q を含むもの", c.in, err, c.wantErr)
			}
			continue
		}
		want := c.want
		if want == nil {
			want = DefaultSkipCalls
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: %q, %v; want %q", c.in, got, err, want)
		}
	}

	// パッケージパスの全体(最後の要素に . があってもよい)と、「パッケージパス.名前」。
	m, err := NewCallMatcher([]string{"gopkg.in/yaml.v3", "example.com/obs.Logger.*", "example.com/m.Inc"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		f    *types.Func
		want bool
	}{
		{fakeFunc("gopkg.in/yaml.v3", "", false, "Marshal"), true},
		{fakeFunc("gopkg.in/yaml.v3", "Encoder", true, "Encode"), true},
		{fakeFunc("gopkg.in/yaml", "", false, "Marshal"), false},
		{fakeFunc("example.com/obs", "Logger", false, "Info"), true},
		{fakeFunc("example.com/obs", "", false, "Info"), false},
		{fakeFunc("example.com/m", "", false, "Inc"), true},
		{fakeFunc("example.com/m", "", false, "Incr"), false},
		{fakeFunc("example.com/m/sub", "", false, "Inc"), false},
	} {
		if got := m.Match(c.f); got != c.want {
			t.Errorf("%s: Match = %v, want %v", c.f.FullName(), got, c.want)
		}
	}
}
