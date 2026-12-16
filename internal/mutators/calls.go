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

// DefaultSkipCalls is the default set of calls that STMT does not delete (used when --skip-calls is
// omitted). It covers only logging with log and log/slog. Deleting a diagnostic log call is hard to
// detect with tests and is not a behavior worth detecting, so it would only add noise as Survived.
// A statement whose receiver or arguments may have side effects is not left out even if it matches
// (PureOperands).
//
// The following are not included.
//   - fmt.Print*: this is the actual output of a CLI (package main) or the output that an Example
//     checks. To leave it out, pass --skip-calls default,fmt.Print*.
//   - fmt.Fprint*: often real output, such as an HTTP response or a write to a file.
//   - log.Fatal* and log.Panic* (and the same methods of Logger): they stop the program, so
//     deleting them changes the control flow.
//   - Configuration such as log.SetOutput and slog.SetDefault: not output itself.
var DefaultSkipCalls = []string{
	"log.Print*",
	"log.Logger.Print*",
	"log/slog.Debug*",
	"log/slog.Info*",
	"log/slog.Warn*",
	"log/slog.Error*",
	"log/slog.Log*",
	// For Logger, only the methods that write logs are listed (not With, Enabled, and so on;
	// Logger.* would also silently leave out methods added in future versions of Go).
	"log/slog.Logger.Debug*",
	"log/slog.Logger.Info*",
	"log/slog.Logger.Warn*",
	"log/slog.Logger.Error*",
	"log/slog.Logger.Log*",
}

// Special values for call patterns.
const (
	SkipCallsDefault = "default" // DefaultSkipCalls
	SkipCallsNone    = "none"    // leave nothing out
)

// ExpandSkipCalls expands default in the values of --skip-calls (already split at commas) to
// DefaultSkipCalls, checks the patterns, and returns them without duplicates. The result for none
// alone is empty.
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
		return nil, fmt.Errorf("%s cannot be combined with other values (to skip nothing, write only %s)", SkipCallsNone, SkipCallsNone)
	}
	return out, nil
}

// checkCallPattern checks the call pattern p, which is either a whole package path (log/slog) or
// "package path.name" (fmt.Print*, log.Logger.Print*). For a method, the name is "type.method". The
// name may be a path.Match pattern, but the package path may not.
func checkCallPattern(p string) error {
	if p == "" {
		return fmt.Errorf("empty pattern (check for consecutive commas)")
	}
	if strings.HasPrefix(p, ".") || strings.HasSuffix(p, ".") || strings.ContainsAny(p, " \t") {
		return fmt.Errorf("invalid pattern: %s (write it like fmt.Print* or log/slog)", p)
	}
	if _, err := path.Match(p, ""); err != nil {
		return fmt.Errorf("invalid pattern: %s (%v)", p, err)
	}
	if pkg, _ := splitPattern(p); strings.ContainsAny(pkg, `*?[\`) {
		return fmt.Errorf("the package path cannot contain wildcards such as *: %s (they are only allowed in the name)", p)
	}
	return nil
}

// splitPattern splits the pattern p into the package path and the rest (".name", or empty if there
// is none) at the first . after the last / (a path whose last element contains a ., such as
// gopkg.in/yaml.v3, matches when written as a whole; Match compares with the actual package path,
// so misreading the boundary does no harm).
func splitPattern(p string) (pkg, rest string) {
	slash := strings.LastIndexByte(p, '/') + 1
	if i := strings.IndexByte(p[slash:], '.'); i >= 0 {
		return p[:slash+i], p[slash+i:]
	}
	return p, ""
}

// CallMatcher selects the callees that STMT does not delete. It remembers the patterns that matched
// and the packages of the callees it has seen (Unused), so it must not be used concurrently.
type CallMatcher struct {
	patterns []string
	used     map[string]bool // patterns that matched a callee
	seen     map[string]bool // package paths of the callees passed to Match
}

// NewCallMatcher returns a CallMatcher for the patterns (as expanded by ExpandSkipCalls).
func NewCallMatcher(patterns []string) (*CallMatcher, error) {
	for _, p := range patterns {
		if err := checkCallPattern(p); err != nil {
			return nil, err
		}
	}
	return &CallMatcher{patterns: patterns, used: map[string]bool{}, seen: map[string]bool{}}, nil
}

// Match reports whether the function f matches any of the patterns. The package path must match
// exactly. The name compared is "name" for a function and "receiver type.name" for a method
// (without pointers and type arguments). Names are compared with path.Match one element at a time,
// split at ., so * does not go past a . (Inc* does not match methods of IncomeReport such as Save;
// a method matches only if written as type.name). All patterns that match are remembered (Unused).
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

// matchName reports whether the pattern p has the form "pkg.name" and its name part matches name.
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

// Unused returns notices for the patterns that matched no callee passed to Match (except those in
// the default list, so that projects that write no logs do not get notices every time). They help
// the user spot typos. For a pattern that seems to use the name of a package (slog.Info), it
// suggests the form with the path (log/slog.Info), based on the package paths of the callees seen.
func (m *CallMatcher) Unused() []string {
	if m == nil {
		return nil
	}
	var out []string
	for _, p := range m.patterns {
		if m.used[p] || slices.Contains(DefaultSkipCalls, p) {
			continue
		}
		hint := "it may be misspelled or no longer needed; write packages by path and methods as Type.Method"
		if s := m.suggest(p); s != "" {
			hint = fmt.Sprintf("write packages by path; did you mean %s?", s)
		}
		out = append(out, fmt.Sprintf("--skip-calls pattern %s matched no call statement (%s)", p, hint))
	}
	return out
}

// suggest returns, for a pattern p whose package part has no / (slog.Info), the form rewritten with
// a package path that was seen and ends with that name (log/slog.Info), or an empty string if there
// is none.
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

// CallName returns the function f in the same form as the patterns (package path.name, or package
// path.type.name for a method). It is used to show which call caused a statement to be left out by
// --skip-calls.
func CallName(f *types.Func) string {
	f = f.Origin()
	name, _ := funcName(f)
	if f.Pkg() == nil {
		return name
	}
	return f.Pkg().Path() + "." + name
}

// funcName returns the name of the function f ("receiver type.name" for a method). It returns false
// if the receiver is of an unnamed type.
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

// Callee returns the function (or method) called by call. It returns nil when call calls a function
// value or a builtin, or is a type conversion.
func Callee(call *ast.CallExpr, info *types.Info) *types.Func {
	fun := ast.Unparen(call.Fun)
	// A call with explicit type arguments (F[int](x)).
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

// PureOperands reports whether nothing in the receiver and argument expressions (including type
// arguments) of call can have side effects. What can have side effects are function calls (other
// than type conversions and builtins without side effects such as len), channel receives, and
// function literals. A function literal is taken to have side effects without looking inside,
// because the logger or LogValue may call it, and assignments and sends in its body also change
// state. Anything that cannot be decided for lack of type information is also taken to have side
// effects. Expressions that may panic (type assertions, division, out-of-range indexes, nil
// dereferences) and the methods that the logger calls internally (String, Error, LogValue) are not
// considered (both are rare, so this errs toward leaving the statement out). It is used to leave
// out call statements from STMT only when all of these expressions are pure (deleting the statement
// log.Println("drop", q.Pop()) also removes the state change of q.Pop(), which tests can detect).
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
		// A package qualifier (log in log.Println) is not evaluated. Anything else is a receiver
		// expression (getLogger() in getLogger().Info).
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

// pureBuiltins holds the builtins without side effects (including the functions of unsafe). It does
// not include append (which may write to the original array), copy, delete, clear, close, panic,
// print, println, and recover.
var pureBuiltins = map[string]bool{
	"len": true, "cap": true, "min": true, "max": true, "complex": true, "real": true, "imag": true, "new": true, "make": true,
	"Sizeof": true, "Alignof": true, "Offsetof": true, "Add": true, "Slice": true, "SliceData": true, "String": true, "StringData": true,
}

// pureExpr reports whether the expression e contains no function calls (other than type conversions
// and builtins without side effects) and no channel receives.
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

// pureCall reports whether call is a type conversion or a call to a builtin without side effects
// (its arguments are not examined).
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

// isPkgName reports whether the identifier id is the name of an (imported) package.
func isPkgName(info *types.Info, id *ast.Ident) bool {
	_, ok := info.Uses[id].(*types.PkgName)
	return ok
}
