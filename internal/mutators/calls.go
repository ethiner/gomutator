package mutators

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"slices"
	"strings"
)

// DefaultSkipCalls は、STMT で消さない呼び出しの既定です(CLI の --skip-calls を省いたとき)。log と log/slog の
// ログだけです。診断のためのログは、消してもテストで見分けにくく、見分けたい振る舞いでもないため、Survived の
// 雑音になります。受け手か引数の式に副作用を持ち得る文は、合っても外しません(PureOperands)。
//
// 次のものは入れません。
//   - fmt.Print*: CLI(main パッケージ)の出力や、Example の // Output: で見る出力そのものです。
//     外すときは --skip-calls default,fmt.Print* と書きます。
//   - fmt.Fprint*: HTTP の応答やファイルへの書き込みなど、本当の出力のことが多い。
//   - log.Fatal*、log.Panic*(と Logger の同じメソッド): プログラムを止めるので、消すと制御の流れが変わる。
//   - log.SetOutput、slog.SetDefault などの設定: 出力そのものではない。
var DefaultSkipCalls = []string{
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

// PureOperands は、呼び出し call の受け手と引数の式(型引数を含む)に、副作用を持ち得るものがないかを返します。
// 副作用を持ち得るのは、関数の呼び出し(型の変換と、len などの副作用のない組み込みを除く)とチャネルの受信です。
// 関数リテラルの中も見ます(呼ばれるかもしれないので、消さないほうに倒す)。型の情報がなくて決められないものも、
// 副作用を持ち得るとみなします。STMT で消さない呼び出しの文を、この式がすべて純粋なものに限るのに使います
// (log.Println("drop", q.Pop()) の文を消すと、q.Pop() の状態の変化も消えるので、テストが見分けられる)。
func PureOperands(call *ast.CallExpr, info *types.Info) bool {
	exprs := slices.Clone(call.Args)
	fun := ast.Unparen(call.Fun)
	switch e := fun.(type) {
	case *ast.IndexExpr:
		exprs = append(exprs, e.Index)
		fun = ast.Unparen(e.X)
	case *ast.IndexListExpr:
		exprs = append(exprs, e.Indices...)
		fun = ast.Unparen(e.X)
	}
	switch e := fun.(type) {
	case *ast.Ident:
	case *ast.SelectorExpr:
		// パッケージの修飾子(log.Println の log)は評価しない。ほかは受け手の式(getLogger().Info の getLogger())。
		if id, ok := ast.Unparen(e.X).(*ast.Ident); !ok || !isPkgName(info, id) {
			exprs = append(exprs, e.X)
		}
	default:
		exprs = append(exprs, fun)
	}
	for _, e := range exprs {
		if !pureExpr(e, info) {
			return false
		}
	}
	return true
}

// pureBuiltins は、副作用のない組み込み関数です(unsafe の関数を含む)。append(元の配列に書くことがある)、copy、
// delete、clear、close、panic、print、println、recover は入れません。
var pureBuiltins = map[string]bool{
	"len": true, "cap": true, "min": true, "max": true, "complex": true, "real": true, "imag": true, "new": true, "make": true,
	"Sizeof": true, "Alignof": true, "Offsetof": true, "Add": true, "Slice": true, "SliceData": true, "String": true, "StringData": true,
}

// pureExpr は、式 e が、関数の呼び出し(型の変換と副作用のない組み込みを除く)とチャネルの受信を含まないかを返します。
func pureExpr(e ast.Expr, info *types.Info) bool {
	pure := true
	ast.Inspect(e, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if !pureCall(n, info) {
				pure = false
			}
		case *ast.UnaryExpr:
			if n.Op == token.ARROW {
				pure = false
			}
		}
		return pure
	})
	return pure
}

// pureCall は、呼び出し call が、型の変換か、副作用のない組み込みの呼び出しかを返します(引数は見ない)。
func pureCall(call *ast.CallExpr, info *types.Info) bool {
	if tv, ok := info.Types[call.Fun]; ok && tv.IsType() {
		return true
	}
	var id *ast.Ident
	switch f := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	}
	if id == nil {
		return false
	}
	b, ok := info.Uses[id].(*types.Builtin)
	return ok && pureBuiltins[b.Name()]
}

// isPkgName は、識別子 id がパッケージの名前(import した名前)かを返します。
func isPkgName(info *types.Info, id *ast.Ident) bool {
	_, ok := info.Uses[id].(*types.PkgName)
	return ok
}
