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

// HashNode は、ノード n を位置の値とコメントを除いて直列化したもののハッシュを返します。
// 空白、改行、コメント、ファイル内の位置が違っても、同じ構文なら同じ値になります。
//
// ast.Inspect は nil の子を飛ばすので、x[a:] と x[:a] を区別できません。そこで reflect で
// すべてのフィールドを、nil も含めて名前つきで書き出します。
//
// 位置(token.Pos)は、値ではなく、あるかないか(NoPos か)だけを書き出します。go/ast には、
// 位置のあるなしだけで意味が変わるフィールドがあるためです(f(xs...) の CallExpr.Ellipsis、
// type T = int の TypeSpec.Assign)。そのため、func() (int) と func() int、var (x = 1) と
// var x = 1 のように括弧だけが違うものも、別の値になります。
func HashNode(n ast.Node) string {
	h := sha256.New()
	writeValue(h, reflect.ValueOf(n))
	return sum(h)
}

// Hash は文字列の並びのハッシュを返します。区切りが混ざらないよう、長さを前に付けます。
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
	objectType  = reflect.TypeOf((*ast.Object)(nil))
	scopeType   = reflect.TypeOf((*ast.Scope)(nil))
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
		// コメントと、識別子の解決結果(循環する)は入れない。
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

// Scope は、ミュータントの ID と再利用の単位になる、トップレベルの宣言 1 つです。
type Scope struct {
	Name string   // 例: "func F"、"func (*T) M"、"var x, y"。重なるときは "#2" などを付ける
	Node ast.Node // *ast.FuncDecl か、GenDecl の中の 1 つの Spec
	Hash string   // ScopeHash
}

// Scopes はファイル f のトップレベルの宣言を Scope に分けます。
// 関数とメソッドは 1 つずつ、var、const、type の宣言はその中の Spec 1 つずつです。
func Scopes(f *ast.File) []Scope {
	var out []Scope
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			out = append(out, Scope{Name: funcName(d), Node: d, Hash: HashNode(d)})
		case *ast.GenDecl:
			for _, s := range d.Specs {
				// GenDecl の Tok(var か const か)も ScopeHash に入れる。
				out = append(out, Scope{Name: specName(d.Tok, s), Node: s, Hash: Hash(d.Tok.String(), HashNode(s))})
			}
		}
	}
	return out
}

// funcName は、メソッドならレシーバーの型を含めた関数の名前を返します。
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
	case *ast.IndexExpr: // ジェネリックな型 T[P]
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

// Paths は root の中の各ノードについて、root からの子の番号の並び(例: "0.3.1")を返します。
// 番号は ast.Inspect がたどる順で、nil の子とコメントは数えません。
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
			// コメントを足しても消しても、パスが変わらないようにする。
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

// MutantKey は、行と列を含まないミュータントの ID です。
func MutantKey(pkgPath, scope, astPath, mutator, original, replacement string) string {
	return Hash(pkgPath, scope, astPath, mutator, original, replacement)
}
