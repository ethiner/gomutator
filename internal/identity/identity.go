package identity

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/token"
	"hash"
	"io"
	"reflect"
	"strconv"
	"strings"
)

// HashNode returns a hash of the node n serialized without position values and comments. The same
// syntax gives the same value even if whitespace, newlines, comments, or the position in the file
// differ.
//
// ast.Inspect skips nil children, so it cannot tell x[a:] from x[:a]. Instead, all fields are
// written out by name with reflect, including nil ones.
//
// For positions (token.Pos), only whether they are set (not NoPos) is written, not the value,
// because go/ast has fields whose meaning depends only on whether the position is set
// (CallExpr.Ellipsis in f(xs...), TypeSpec.Assign in type T = int). As a result, code that differs
// only in parentheses, such as func() (int) and func() int, or var (x = 1) and var x = 1, gets
// different values.
func HashNode(n ast.Node) string {
	h := sha256.New()
	writeValue(h, reflect.ValueOf(n))
	return sum(h)
}

// Hash returns a hash of a sequence of strings. Each is prefixed with its length so that boundaries
// cannot be confused.
func Hash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s;", len(p), p)
	}
	return sum(h)
}

func sum(h hash.Hash) string {
	return hex.EncodeToString(h.Sum(nil)[:16])
}

var (
	posType     = reflect.TypeOf(token.Pos(0))
	commentType = reflect.TypeOf((*ast.CommentGroup)(nil))
	commentsTyp = reflect.TypeOf([]*ast.CommentGroup(nil))
	objectType  = reflect.TypeOf((*ast.Object)(nil)) //nolint:staticcheck // Fields of the deprecated types are still in the syntax tree and must be left out.
	scopeType   = reflect.TypeOf((*ast.Scope)(nil))  //nolint:staticcheck // The same as objectType.
)

func writeValue(w io.Writer, v reflect.Value) {
	switch v.Type() {
	case posType:
		if token.Pos(v.Int()).IsValid() {
			io.WriteString(w, "p")
		} else {
			io.WriteString(w, "_")
		}
		return
	case commentType, commentsTyp, objectType, scopeType:
		// Leave out comments and the results of identifier resolution (which are cyclic).
		io.WriteString(w, "_")
		return
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			io.WriteString(w, "nil")
			return
		}
		writeValue(w, v.Elem())
	case reflect.Struct:
		t := v.Type()
		fmt.Fprintf(w, "%s{", t.Name())
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			io.WriteString(w, f.Name)
			io.WriteString(w, "=")
			writeValue(w, v.Field(i))
			io.WriteString(w, ",")
		}
		io.WriteString(w, "}")
	case reflect.Slice:
		fmt.Fprintf(w, "[%d:", v.Len())
		for i := 0; i < v.Len(); i++ {
			writeValue(w, v.Index(i))
			io.WriteString(w, ",")
		}
		io.WriteString(w, "]")
	case reflect.String:
		io.WriteString(w, strconv.Quote(v.String()))
	case reflect.Bool:
		io.WriteString(w, strconv.FormatBool(v.Bool()))
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		io.WriteString(w, strconv.FormatInt(v.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		io.WriteString(w, strconv.FormatUint(v.Uint(), 10))
	default:
		fmt.Fprintf(w, "?%s", v.Kind())
	}
}

// Scope is one top-level declaration, the unit of mutant IDs and of reuse.
type Scope struct {
	Name string   // for example "func F", "func (*T) M", "var x, y"; duplicates get a suffix such as "#2"
	Node ast.Node // *ast.FuncDecl, or one Spec in a GenDecl
	Hash string   // ScopeHash
}

// Scopes splits the top-level declarations of the file f into Scopes: one per function or method,
// and one per Spec in var, const, and type declarations.
func Scopes(f *ast.File) []Scope {
	var out []Scope
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			out = append(out, Scope{Name: funcName(d), Node: d, Hash: HashNode(d)})
		case *ast.GenDecl:
			for _, s := range d.Specs {
				// Include the Tok of the GenDecl (var or const) in ScopeHash too.
				out = append(out, Scope{Name: specName(d.Tok, s), Node: s, Hash: Hash(d.Tok.String(), HashNode(s))})
			}
		}
	}
	return out
}

// funcName returns the name of a function, including the receiver type for a method.
func funcName(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return "func " + d.Name.Name
	}
	return fmt.Sprintf("func (%s) %s", typeName(d.Recv.List[0].Type), d.Name.Name)
}

func typeName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.StarExpr:
		return "*" + typeName(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.IndexExpr: // generic type T[P]
		return typeName(e.X)
	case *ast.IndexListExpr:
		return typeName(e.X)
	case *ast.ParenExpr:
		return typeName(e.X)
	}
	return "?"
}

func specName(tok token.Token, s ast.Spec) string {
	switch s := s.(type) {
	case *ast.ValueSpec:
		names := make([]string, len(s.Names))
		for i, n := range s.Names {
			names[i] = n.Name
		}
		return tok.String() + " " + strings.Join(names, ", ")
	case *ast.TypeSpec:
		return "type " + s.Name.Name
	case *ast.ImportSpec:
		return "import " + s.Path.Value
	}
	return tok.String()
}

// Paths returns, for each node in root, the sequence of child numbers from root (for example
// "0.3.1"). The numbers follow the order of ast.Inspect and do not count nil children and comments.
func Paths(root ast.Node) map[ast.Node]string {
	paths := map[ast.Node]string{}
	var stack []string
	var counts []int
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			counts = counts[:len(counts)-1]
			return true
		}
		switch n.(type) {
		case *ast.CommentGroup, *ast.Comment:
			// Keep the paths unchanged when comments are added or removed.
			return false
		}
		p := ""
		if len(counts) > 0 {
			i := counts[len(counts)-1]
			counts[len(counts)-1]++
			if parent := stack[len(stack)-1]; parent == "" {
				p = strconv.Itoa(i)
			} else {
				p = parent + "." + strconv.Itoa(i)
			}
		}
		paths[n] = p
		stack = append(stack, p)
		counts = append(counts, 0)
		return true
	})
	return paths
}

// MutantKey returns the ID of a mutant, which does not contain line and column numbers.
func MutantKey(pkgPath, scope, astPath, mutator, original, replacement string) string {
	return Hash(pkgPath, scope, astPath, mutator, original, replacement)
}
