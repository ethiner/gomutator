package mutators

import (
	"fmt"
	"go/ast"
	"go/types"
	"path"
	"slices"
	"strings"
)

// DefaultSkipCalls は、STMT で消さない呼び出しの既定です(CLI の --skip-calls を省いたとき)。ログと、標準出力への
// 表示だけです。消してもテストで見分けにくく、見分けたい振る舞いでもないため、Survived の雑音になります。
//
// 次のものは入れません。
//   - log.Fatal*、log.Panic*(と Logger の同じメソッド): プログラムを止めるので、消すと制御の流れが変わる。
//   - fmt.Fprint*: HTTP の応答やファイルへの書き込みなど、本当の出力のことが多い。
//   - log.SetOutput、slog.SetDefault などの設定: 出力そのものではない。
var DefaultSkipCalls = []string{
	"fmt.Print*",
	"log.Print*",
	"log.Logger.Print*",
	"log/slog.Debug*",
	"log/slog.Info*",
	"log/slog.Warn*",
	"log/slog.Error*",
	"log/slog.Log*",
	"log/slog.Logger.*",
}

// 呼び出しのパターンの特別な値です。
const (
	SkipCallsDefault = "default" // DefaultSkipCalls
	SkipCallsNone    = "none"    // 何も外さない
)

// ExpandSkipCalls は、--skip-calls の値(カンマで分けたもの)の default を DefaultSkipCalls に広げ、パターンを
// 確かめて、重ならないように並べて返します。none だけなら空です。
func ExpandSkipCalls(values []string) ([]string, error) {
	out := []string{}
	none := false
	for _, v := range values {
		switch v {
		case SkipCallsNone:
			none = true
			continue
		case SkipCallsDefault:
			for _, p := range DefaultSkipCalls {
				if !slices.Contains(out, p) {
					out = append(out, p)
				}
			}
			continue
		}
		if err := checkCallPattern(v); err != nil {
			return nil, err
		}
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	if none && (len(out) > 0 || len(values) > 1) {
		return nil, fmt.Errorf("%s はほかと一緒に使えません(何も外さないときは %s だけを書いてください)", SkipCallsNone, SkipCallsNone)
	}
	return out, nil
}

// checkCallPattern は、呼び出しのパターン p を確かめます。p は、パッケージパスの全体(log/slog)か、
// 「パッケージパス.名前」(fmt.Print*、log.Logger.Print*)です。名前はメソッドなら「型.メソッド」で、path.Match の
// パターンを使えます。パッケージパスには使えません。
func checkCallPattern(p string) error {
	if p == "" {
		return fmt.Errorf("空のパターンがあります(カンマが続いていないか確かめてください)")
	}
	if strings.HasPrefix(p, ".") || strings.HasSuffix(p, ".") || strings.ContainsAny(p, " \t") {
		return fmt.Errorf("パターンが正しくありません: %s(fmt.Print* や log/slog のように書いてください)", p)
	}
	if _, err := path.Match(p, ""); err != nil {
		return fmt.Errorf("パターンが正しくありません: %s(%v)", p, err)
	}
	// パッケージパスと名前の境目は、最後の / のあとの最初の . です(gopkg.in/yaml.v3 のような、最後の要素に . がある
	// パスは、全体で書けば合います。Match は実際のパッケージパスで比べるので、境目の読み違いは起きない)。
	pkg := p
	if i := strings.IndexByte(p[strings.LastIndexByte(p, '/')+1:], '.'); i >= 0 {
		pkg = p[:strings.LastIndexByte(p, '/')+1+i]
	}
	if strings.ContainsAny(pkg, `*?[\`) {
		return fmt.Errorf("パッケージパスには * などを使えません: %s(名前の部分にだけ使えます)", p)
	}
	return nil
}

// CallMatcher は、STMT で消さない呼び出し先を選びます。
type CallMatcher struct {
	patterns []string
}

// NewCallMatcher は、パターン(ExpandSkipCalls で広げたもの)の CallMatcher を作ります。
func NewCallMatcher(patterns []string) (*CallMatcher, error) {
	for _, p := range patterns {
		if err := checkCallPattern(p); err != nil {
			return nil, err
		}
	}
	return &CallMatcher{patterns: patterns}, nil
}

// Match は、関数 f がパターンのどれかに合うかを返します。パッケージパスは完全に一致するものだけで、名前は、
// 関数なら「名前」、メソッドなら「受け手の型.名前」(ポインターと型引数は外す)で比べます。
func (m *CallMatcher) Match(f *types.Func) bool {
	if m == nil || f == nil || f.Pkg() == nil {
		return false
	}
	f = f.Origin()
	name, ok := funcName(f)
	if !ok {
		return false
	}
	pkg := f.Pkg().Path()
	for _, p := range m.patterns {
		if p == pkg {
			return true
		}
		if rest, ok := strings.CutPrefix(p, pkg+"."); ok {
			if matched, _ := path.Match(rest, name); matched {
				return true
			}
		}
	}
	return false
}

// funcName は、関数 f の名前(メソッドなら「受け手の型.名前」)を返します。受け手が名前のない型のときは false です。
func funcName(f *types.Func) (string, bool) {
	sig, _ := f.Type().(*types.Signature)
	if sig == nil || sig.Recv() == nil {
		return f.Name(), true
	}
	t := types.Unalias(sig.Recv().Type())
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	if n, ok := t.(*types.Named); ok {
		return n.Obj().Name() + "." + f.Name(), true
	}
	return "", false
}

// Callee は、呼び出し call の呼び出し先の関数(メソッドを含む)を返します。関数の値や組み込み、型の変換を呼ぶ
// ときは nil です。
func Callee(call *ast.CallExpr, info *types.Info) *types.Func {
	fun := ast.Unparen(call.Fun)
	// 型引数を明示した呼び出し(F[int](x))。
	switch e := fun.(type) {
	case *ast.IndexExpr:
		fun = ast.Unparen(e.X)
	case *ast.IndexListExpr:
		fun = ast.Unparen(e.X)
	}
	var id *ast.Ident
	switch e := fun.(type) {
	case *ast.Ident:
		id = e
	case *ast.SelectorExpr:
		id = e.Sel
	default:
		return nil
	}
	f, _ := info.Uses[id].(*types.Func)
	return f
}
