package instrument

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"go/version"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/ethiner/gomutator/internal/identity"
	"github.com/ethiner/gomutator/internal/mutators"
)

// EnvActive は有効にするミュータントの ID を渡す環境変数の名前です。
const EnvActive = "GOMUTATOR_ACTIVE"

// RuntimeFileName は overlay でパッケージに追加するランタイムファイルの名前です。
const RuntimeFileName = "zz_gomutator_runtime.go"

// 埋め込むコードが使う識別子です。対象パッケージの識別子と衝突しないかを確かめます。
const (
	identActive  = "_gomutator_active"
	identOrdered = "_gomutator_ordered"
	identCmp     = "_gomutator_cmp"
	identTable   = "_gomutator_ror"
)

var runtimeIdents = []string{identActive, identOrdered, identCmp, identTable}

// minGoVersion は、ランタイムファイルがジェネリクスを使うために必要な言語のバージョンです。
const minGoVersion = "go1.18"

// Mutant は埋め込んだ 1 つのミュータントです。
type Mutant struct {
	ID   int // この実行の中での番号。GOMUTATOR_ACTIVE に渡す
	Site int // ミュータントを埋め込む比較の ID(Site.ID)
	// Key は行と列を含まない ID で、実行をまたいで同じミュータントを指します(internal/identity)。
	Key       string
	Scope     string // ミュータントを含むトップレベルの宣言の名前
	ScopeHash string // そのスコープの正規化した AST のハッシュ
	PkgPath   string
	File      string         // 元ファイルの絶対パス
	Pos       token.Position // 演算子の位置
	// StartLine と EndLine は、比較式が占める行の範囲です(--since の交差の判定に使う)。
	StartLine, EndLine int
	Mutator            string
	Original           string
	Replacement        string
}

// Package は変換の対象になる、型検査済みのパッケージです。
type Package struct {
	PkgPath   string
	Name      string
	Dir       string
	GoVersion string // go.mod の go の値(例: "1.22")。わからなければ空
	GoMod     string // go.mod の絶対パス。わからなければ空
	Fset      *token.FileSet
	Files     []*ast.File // テストでないソースファイル
	Types     *types.Package
	Info      *types.Info
}

// Site はミュータントを埋め込む 1 か所(1 つの比較式)です。
// コンパイルできるかどうかは置換先の演算子によらないので、外すときはこの単位で外します。
type Site struct {
	ID      int // この比較の最初のミュータントの ID
	PkgPath string
	File    string // 元ファイルの絶対パス
	Mutants []Mutant
	// Unwrappable は、型検査で、包むとビルドできないとわかった理由です(名前付きの bool 型として
	// 使われている比較など)。空でなければ、この比較は埋め込まず、CompileError として報告します。
	Unwrappable string

	start, opOff, opEnd, end int // 元ファイルのバイトオフセット
	op                       token.Token
}

// Options は New の設定です。
type Options struct {
	// NoResultTypeCheck は、比較の結果の型が bool でない場所も、包めないとみなさずに埋め込みます。
	// ビルドが失敗したときの処理をテストするためのものです。
	NoResultTypeCheck bool
}

// Instrumenter は、ミュータントの ID を決めたあと、選んだ比較だけを埋め込んだファイルを
// 何度でも書き出せるようにします。ID は書き出し方によらず変わりません。
type Instrumenter struct {
	Sites   []*Site
	Mutants []Mutant
	files   []*srcFile
	pkgs    []*Package
}

type srcFile struct {
	pkg   int // pkgs の添字
	index int // パッケージ内のファイルの番号
	path  string
	src   []byte
	sites []*Site
}

// New は pkgs のすべての比較を調べて、ミュータントの ID を 0 から順に振ります。
// 元ファイルは読むだけです。
func New(pkgs []*Package, opts Options) (*Instrumenter, error) {
	in := &Instrumenter{pkgs: pkgs}
	nextID := 0
	for pi, p := range pkgs {
		if err := checkCollisions(p); err != nil {
			return nil, err
		}
		scopeNames := map[string]int{} // 同じ名前のスコープ(init の複数定義など)を区別する
		for fi, f := range p.Files {
			if ast.IsGenerated(f) {
				continue
			}
			path := p.Fset.File(f.Pos()).Name()
			src, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			sites, err := planFile(p, f, src, &nextID, scopeNames, opts)
			if err != nil {
				return nil, fmt.Errorf("%s の変換に失敗しました: %w", path, err)
			}
			if len(sites) == 0 {
				continue
			}
			if p.GoVersion != "" && version.Compare("go"+p.GoVersion, minGoVersion) < 0 {
				return nil, fmt.Errorf("%s の go.mod の go が %s です。ミュータントの埋め込みにはジェネリクスを使うので、1.18 以上が必要です", p.PkgPath, p.GoVersion)
			}
			in.files = append(in.files, &srcFile{pkg: pi, index: fi, path: path, src: src, sites: sites})
			in.Sites = append(in.Sites, sites...)
			for _, s := range sites {
				in.Mutants = append(in.Mutants, s.Mutants...)
			}
		}
	}
	return in, nil
}

// Output は Write で書き出したファイルの情報です。
type Output struct {
	// Overlay は元ファイルの絶対パスから、変換後のファイルの絶対パスへの対応です。
	// ランタイムファイルの追加も含みます。
	Overlay map[string]string
	files   map[string]*outFile // 変換後のファイルの絶対パス(正規化済み)をキーにする
}

type outFile struct {
	content []byte
	spans   []span
}

// span は変換後のファイルで、1 か所の比較を包んだ呼び出しが占める範囲 [start, end) です。
type span struct {
	start, end int
	site       *Site
}

// Write は、include が true を返す比較だけを埋め込んだファイルを outDir に書き出します。
// Unwrappable の比較は、include によらず埋め込みません。
// 比較のあるパッケージには、埋め込む比較が 1 つもなくてもランタイムファイルを足します。
// outDir は空のディレクトリにしてください(前の書き出しのファイルを残さないため)。
func (in *Instrumenter) Write(outDir string, include func(*Site) bool) (*Output, error) {
	out := &Output{Overlay: map[string]string{}, files: map[string]*outFile{}}
	runtimeDone := map[int]bool{}
	for _, f := range in.files {
		p := in.pkgs[f.pkg]
		pkgOut := filepath.Join(outDir, fmt.Sprintf("p%d", f.pkg))
		if err := os.MkdirAll(pkgOut, 0o755); err != nil {
			return nil, err
		}
		if !runtimeDone[f.pkg] {
			runtimeDone[f.pkg] = true
			rt := filepath.Join(pkgOut, RuntimeFileName)
			if err := os.WriteFile(rt, RuntimeSource(p.Name), 0o644); err != nil {
				return nil, err
			}
			out.Overlay[filepath.Join(p.Dir, RuntimeFileName)] = rt
		}
		var sites []*Site
		for _, s := range f.sites {
			if s.Unwrappable == "" && (include == nil || include(s)) {
				sites = append(sites, s)
			}
		}
		if len(sites) == 0 {
			continue
		}
		content, spans := applySites(f.src, sites)
		dst := filepath.Join(pkgOut, fmt.Sprintf("f%d_%s", f.index, filepath.Base(f.path)))
		if err := os.WriteFile(dst, content, 0o644); err != nil {
			return nil, err
		}
		out.Overlay[f.path] = dst
		out.files[normPath(dst)] = &outFile{content: content, spans: spans}
	}
	return out, nil
}

// SiteAt は、変換後のファイル file の line 行 col 列(1 から数える、バイト単位)を含む比較のうち、
// 一番内側のものを返します。file は変換後のファイルのパスでも、元ファイルのパスでも構いません。
// 見つからなければ nil を返します。
func (o *Output) SiteAt(file string, line, col int) *Site {
	f, ok := o.files[normPath(file)]
	if !ok {
		dst, ok2 := o.Overlay[file]
		if !ok2 {
			for k, v := range o.Overlay {
				if normPath(k) == normPath(file) {
					dst, ok2 = v, true
					break
				}
			}
		}
		if !ok2 {
			return nil
		}
		if f, ok = o.files[normPath(dst)]; !ok {
			return nil
		}
	}
	off := offsetOf(f.content, line, col)
	if off < 0 {
		return nil
	}
	var best *span
	for i := range f.spans {
		sp := &f.spans[i]
		if sp.start <= off && off < sp.end && (best == nil || sp.end-sp.start < best.end-best.start) {
			best = sp
		}
	}
	if best == nil {
		return nil
	}
	return best.site
}

// offsetOf は line 行 col 列のバイトオフセットを返します。範囲の外なら -1 です。
func offsetOf(content []byte, line, col int) int {
	if line < 1 || col < 1 {
		return -1
	}
	off := 0
	for l := 1; l < line; l++ {
		i := bytes.IndexByte(content[off:], '\n')
		if i < 0 {
			return -1
		}
		off += i + 1
	}
	off += col - 1
	if off > len(content) {
		return -1
	}
	return off
}

func normPath(p string) string {
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

// Result は Instrument の結果です。
type Result struct {
	Mutants []Mutant
	Overlay map[string]string
}

// Instrument は pkgs の全ミュータントを埋め込んだファイルを outDir に書き出します。
// New と Write をまとめて呼ぶのと同じです。
func Instrument(pkgs []*Package, outDir string) (*Result, error) {
	in, err := New(pkgs, Options{})
	if err != nil {
		return nil, err
	}
	out, err := in.Write(outDir, nil)
	if err != nil {
		return nil, err
	}
	return &Result{Mutants: in.Mutants, Overlay: out.Overlay}, nil
}

// WriteOverlay は go build の -overlay に渡す JSON を path に書き出します。
func WriteOverlay(path string, overlay map[string]string) error {
	b, err := json.MarshalIndent(struct{ Replace map[string]string }{overlay}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// checkCollisions は、ランタイムファイルの名前と識別子が対象パッケージと衝突しないかを確かめます。
// テストファイルの中の衝突は、ここでは調べません(ビルドの失敗として見つかります)。
func checkCollisions(p *Package) error {
	rt := filepath.Join(p.Dir, RuntimeFileName)
	if _, err := os.Stat(rt); err == nil {
		return fmt.Errorf("%s にはすでに %s があるため、ランタイムファイルを追加できません", p.Dir, RuntimeFileName)
	}
	for _, name := range runtimeIdents {
		if p.Types.Scope().Lookup(name) != nil {
			return fmt.Errorf("パッケージ %s に識別子 %s がすでにあるため、ミュータントを埋め込めません", p.PkgPath, name)
		}
	}
	return nil
}

// planFile はファイル f の比較を調べ、ID を振った Site の一覧を返します。
//
// 各ミュータントには、行と列を含まない MutantKey と、それを含むスコープ(トップレベルの宣言)の
// ScopeHash を付けます。scopeNames はパッケージ内で使ったスコープの名前の数です。
func planFile(p *Package, f *ast.File, src []byte, nextID *int, scopeNames map[string]int, opts Options) ([]*Site, error) {
	tf := p.Fset.File(f.Pos())
	if tf.Size() != len(src) {
		return nil, fmt.Errorf("パースしたときとファイルの大きさが違います")
	}
	var sites []*Site
	for _, sc := range identity.Scopes(f) {
		scopeNames[sc.Name]++
		if n := scopeNames[sc.Name]; n > 1 {
			sc.Name = fmt.Sprintf("%s#%d", sc.Name, n)
		}
		sites = append(sites, planScope(p, tf, sc, nextID, opts)...)
	}
	return sites, nil
}

// planScope はスコープ sc の中の比較を調べます。
func planScope(p *Package, tf *token.File, sc identity.Scope, nextID *int, opts Options) []*Site {
	var sites []*Site
	paths := identity.Paths(sc.Node)
	ast.Inspect(sc.Node, func(n ast.Node) bool {
		e, ok := n.(*ast.BinaryExpr)
		if !ok {
			return true
		}
		ms := mutators.RORAnyResult(e, p.Info)
		if len(ms) == 0 {
			return true
		}
		opOff := tf.Offset(e.OpPos)
		s := &Site{
			ID:      *nextID,
			PkgPath: p.PkgPath,
			File:    tf.Name(),
			start:   tf.Offset(e.X.Pos()),
			opOff:   opOff,
			opEnd:   opOff + len(e.Op.String()),
			end:     tf.Offset(e.Y.End()),
			op:      e.Op,
		}
		if t := p.Info.TypeOf(e); !opts.NoResultTypeCheck && !mutators.ResultIsBool(t) {
			s.Unwrappable = fmt.Sprintf("比較の結果が %s 型として使われているので、bool を返すヘルパーで包むとビルドできません",
				types.TypeString(t, types.RelativeTo(p.Types)))
		}
		pos := p.Fset.Position(e.OpPos)
		for _, m := range ms {
			orig, repl := m.Original.String(), m.Replacement.String()
			s.Mutants = append(s.Mutants, Mutant{
				ID:          *nextID,
				Site:        s.ID,
				Key:         identity.MutantKey(p.PkgPath, sc.Name, paths[e], m.Mutator, orig, repl),
				Scope:       sc.Name,
				ScopeHash:   sc.Hash,
				PkgPath:     p.PkgPath,
				File:        tf.Name(),
				Pos:         pos,
				StartLine:   tf.Line(e.X.Pos()),
				EndLine:     tf.Line(e.Y.End()),
				Mutator:     m.Mutator,
				Original:    orig,
				Replacement: repl,
			})
			*nextID++
		}
		sites = append(sites, s)
		return true
	})
	return sites
}

// edit はバイトオフセット off への挿入または置換です。
type edit struct {
	off, end int // 置き換える範囲 [off, end)。挿入なら off == end
	text     string
	// 同じ位置の挿入を並べるための値です。閉じ括弧を先、開き括弧を後に置きます。
	order int
	site  *Site
	kind  int // editOpen、editOp、editClose
}

const (
	editOpen = iota
	editOp
	editClose
)

// applySites は sites を包んだソースと、変換後のソースで各比較が占める範囲を返します。
// 書き換えは元のバイト列への挿入と置換だけで、改行を足さないので行番号は変わりません。
func applySites(src []byte, sites []*Site) ([]byte, []span) {
	var edits []edit
	for _, s := range sites {
		// 入れ子のとき、外側の式ほど開き括弧を前に、閉じ括弧を後に置く。
		width := s.end - s.start
		edits = append(edits,
			edit{off: s.start, end: s.start, text: fmt.Sprintf("%s(%d, %d, ", identCmp, s.ID, mutators.OpIndex(s.op)), order: 1<<30 - width, site: s, kind: editOpen},
			edit{off: s.opOff, end: s.opEnd, text: ",", site: s, kind: editOp},
			edit{off: s.end, end: s.end, text: ")", order: -(1<<30 - width), site: s, kind: editClose},
		)
	}
	sort.SliceStable(edits, func(i, j int) bool {
		if edits[i].off != edits[j].off {
			return edits[i].off < edits[j].off
		}
		return edits[i].order < edits[j].order
	})
	var buf bytes.Buffer
	last := 0
	starts := map[*Site]int{}
	var spans []span
	for _, e := range edits {
		buf.Write(src[last:e.off])
		switch e.kind {
		case editOpen:
			starts[e.site] = buf.Len()
		}
		buf.WriteString(e.text)
		if e.kind == editClose {
			spans = append(spans, span{start: starts[e.site], end: buf.Len(), site: e.site})
		}
		last = e.end
	}
	buf.Write(src[last:])
	return buf.Bytes(), spans
}
