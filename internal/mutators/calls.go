package mutators

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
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
	// Logger はログを書くメソッドだけです(With、Enabled などは入れない。Logger.* だと、これからの Go で足される
	// メソッドまで黙って外すため)。
	"log/slog.Logger.Debug*",
	"log/slog.Logger.Info*",
	"log/slog.Logger.Warn*",
	"log/slog.Logger.Error*",
	"log/slog.Logger.Log*",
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
	if pkg, _ := splitPattern(p); strings.ContainsAny(pkg, `*?[\`) {
		return fmt.Errorf("パッケージパスには * などを使えません: %s(名前の部分にだけ使えます)", p)
	}
	return nil
}

// splitPattern は、パターン p をパッケージパスの部分と、その後ろ(「.名前」。なければ空)に分けます。境目は、最後の / の
// あとの最初の . です(gopkg.in/yaml.v3 のような、最後の要素に . があるパスは、全体で書けば合います。Match は実際の
// パッケージパスで比べるので、境目の読み違いは起きない)。
func splitPattern(p string) (pkg, rest string) {
	slash := strings.LastIndexByte(p, '/') + 1
	if i := strings.IndexByte(p[slash:], '.'); i >= 0 {
		return p[:slash+i], p[slash+i:]
	}
	return p, ""
}

// CallMatcher は、STMT で消さない呼び出し先を選びます。合ったパターンと、見た呼び出し先のパッケージを覚えるので
// (Unused)、並行には使えません。
type CallMatcher struct {
	patterns []string
	used     map[string]bool // 呼び出し先に合ったパターン
	seen     map[string]bool // Match に渡された呼び出し先のパッケージパス
}

// NewCallMatcher は、パターン(ExpandSkipCalls で広げたもの)の CallMatcher を作ります。
func NewCallMatcher(patterns []string) (*CallMatcher, error) {
	for _, p := range patterns {
		if err := checkCallPattern(p); err != nil {
			return nil, err
		}
	}
	return &CallMatcher{patterns: patterns, used: map[string]bool{}, seen: map[string]bool{}}, nil
}

// Match は、関数 f がパターンのどれかに合うかを返します。パッケージパスは完全に一致するものだけで、名前は、
// 関数なら「名前」、メソッドなら「受け手の型.名前」(ポインターと型引数は外す)で比べます。名前は . で区切った
// 要素ごとに path.Match で比べるので、* は . を越えません(Inc* は IncomeReport.Save のメソッドに合わない。
// メソッドは 型.名前 と書いたときだけ合う)。合ったパターンはすべて覚えます(Unused)。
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
	m.seen[pkg] = true
	matched := false
	for _, p := range m.patterns {
		if p == pkg || matchName(p, pkg, name) {
			m.used[p] = true
			matched = true
		}
	}
	return matched
}

// matchName は、パターン p が「pkg.名前」の形で、名前の部分が name に合うかを返します。
func matchName(p, pkg, name string) bool {
	rest, ok := strings.CutPrefix(p, pkg+".")
	if !ok {
		return false
	}
	ps, ns := strings.Split(rest, "."), strings.Split(name, ".")
	if len(ps) != len(ns) {
		return false
	}
	for i := range ps {
		if matched, _ := path.Match(ps[i], ns[i]); !matched {
			return false
		}
	}
	return true
}

// Unused は、Match のどの呼び出し先にも合わなかったパターンの知らせです(既定のリストのパターンは除く。ログを書かない
// プロジェクトで、毎回知らせないため)。書き誤りに気づけるようにします。パッケージの名前で書いたらしいパターン
// (slog.Info)には、見た呼び出し先のパッケージパスから、パスで書いた形(log/slog.Info)を勧めます。
func (m *CallMatcher) Unused() []string {
	if m == nil {
		return nil
	}
	var out []string
	for _, p := range m.patterns {
		if m.used[p] || slices.Contains(DefaultSkipCalls, p) {
			continue
		}
		hint := "書き誤りか、いらなくなったパターンかもしれません。パッケージはパスで、メソッドは 型.名前 で書きます"
		if s := m.suggest(p); s != "" {
			hint = fmt.Sprintf("パッケージはパスで書きます。%s ではありませんか", s)
		}
		out = append(out, fmt.Sprintf("--skip-calls のパターン %s は、どの呼び出しの文にも合いませんでした(%s)", p, hint))
	}
	return out
}

// suggest は、パッケージの部分に / のないパターン p(slog.Info)について、その名前で終わる、見たパッケージパスで
// 書き直した形(log/slog.Info)を返します。なければ空です。
func (m *CallMatcher) suggest(p string) string {
	pkg, rest := splitPattern(p)
	if strings.Contains(pkg, "/") {
		return ""
	}
	for _, s := range slices.Sorted(maps.Keys(m.seen)) {
		if strings.HasSuffix(s, "/"+pkg) {
			return s + rest
		}
	}
	return ""
}

// CallName は、関数 f をパターンと同じ形(パッケージパス.名前。メソッドは パッケージパス.型.名前)で返します。
// --skip-calls で外した文を、どの呼び出しで外したか示すのに使います。
func CallName(f *types.Func) string {
	f = f.Origin()
	name, _ := funcName(f)
	if f.Pkg() == nil {
		return name
	}
	return f.Pkg().Path() + "." + name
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
// 副作用を持ち得るのは、関数の呼び出し(型の変換と、len などの副作用のない組み込みを除く)と、チャネルの受信と、
// 関数リテラルです。関数リテラルは、中を見ずに副作用を持ち得るとみなします(ロガーや LogValue から呼ばれ得て、本体の
// 代入や送信も状態を変えるため)。型の情報がなくて決められないものも、
// 副作用を持ち得るとみなします。panic し得る式(型アサーション、割り算、範囲外、nil の参照)と、ロガーが中で呼ぶ
// メソッド(String、Error、LogValue)は見ません(どちらもまれなので、外すほうに倒す)。STMT で消さない呼び出しの文を、この式がすべて純粋なものに限るのに使います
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
		case *ast.FuncLit:
			pure = false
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
