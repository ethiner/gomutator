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
	"slices"
	"sort"
	"strings"

	"github.com/ethiner/gomutator/internal/identity"
	"github.com/ethiner/gomutator/internal/mutators"
)

// EnvActive は有効にするミュータントの ID を渡す環境変数の名前です。
const EnvActive = "GOMUTATOR_ACTIVE"

// EnvRecord は、記録のモード(感染したミュータントの ID を書くファイル)を渡す環境変数の名前です(RuntimeSource)。
const EnvRecord = "GOMUTATOR_RECORD"

// EnvMapOrder は、記録のモードで map の range の順を変える(asc か desc)ことを渡す環境変数の名前です(RuntimeSource の
// _gomutator_seq)。
const EnvMapOrder = "GOMUTATOR_MAPORDER"

// mapOrderGoVersion は、map の range を包む(range over func を使う)のに必要な言語のバージョンです。
const mapOrderGoVersion = "go1.23"

// RuntimeFileName は overlay でパッケージに追加するランタイムファイルの名前です。
const RuntimeFileName = "zz_gomutator_runtime.go"

// 埋め込むコードが使う識別子です。対象パッケージの識別子と衝突しないかを確かめます。
const (
	identActive  = "_gomutator_active"
	identOrdered = "_gomutator_ordered"
	identCmp     = "_gomutator_cmp"
	identTable   = "_gomutator_ror"
	identInt     = "_gomutator_int"
	identFloat   = "_gomutator_float"
	identAOR     = "_gomutator_aor"
	identIArith  = "_gomutator_iarith"
	identFArith  = "_gomutator_farith"
	identCond    = "_gomutator_cond"
	identOn      = "_gomutator_on"
	identZero    = "_gomutator_zero"
	identIAssign = "_gomutator_iassign"
	identFAssign = "_gomutator_fassign"
	identSeq     = "_gomutator_seq"
)

var runtimeIdents = []string{identActive, identOrdered, identCmp, identTable, identInt, identFloat,
	identAOR, identIArith, identFArith, identCond, identOn, identZero, identIAssign, identFAssign,
	// 記録のモード(RuntimeSource)の識別子と、import の別名
	"_gomutator_recPath", "_gomutator_recOn", "_gomutator_recSeen", "_gomutator_recMu", "_gomutator_recFile",
	"_gomutator_infect", "_gomutator_recFail", "_gomutator_recDone", "_gomutator_cmpop", "_gomutator_recCmp", "_gomutator_iop",
	"_gomutator_recIArith", "_gomutator_fop", "_gomutator_recFArith", "_gomutator_fsame", "_gomutator_recZero",
	"_gomutator_isZero", "_gomutator_math", "_gomutator_reflect", "_gomutator_sync", "_gomutator_atomic",
	"_gomutator_unsafe",
	// map の range の包み(RuntimeSource)
	identSeq, "_gomutator_mapOrder", "_gomutator_mapSlow", "_gomutator_seqSlow", "_gomutator_recMap", "_gomutator_recMapSeen",
	"_gomutator_seqSorted", "_gomutator_keyCmp", "_gomutator_cmp3", "_gomutator_sort"}

// minGoVersion は、ランタイムファイルがジェネリクスを使うために必要な言語のバージョンです。
const minGoVersion = "go1.18"

// Mutant は埋め込んだ 1 つのミュータントです。
type Mutant struct {
	ID   int // この実行の中での番号。GOMUTATOR_ACTIVE に渡す
	Site int // ミュータントを埋め込む変異の場所の ID(Site.ID)
	// Key は行と列を含まない ID で、実行をまたいで同じミュータントを指します(internal/identity)。
	Key       string
	Scope     string // ミュータントを含むトップレベルの宣言の名前
	ScopeHash string // そのスコープの正規化した AST のハッシュ
	PkgPath   string
	File      string         // 元ファイルの絶対パス
	Pos       token.Position // 演算子の位置(条件、文、return では、その先頭)
	// End は、置き換えた範囲(演算子、条件、文、return)の直後の位置です。レポートに使います。
	End token.Position
	// StartLine と EndLine は、変異の場所が占める行の範囲です(--since の交差の判定に使う)。
	// 比較と算術は二項式全体、代入演算子は代入文、COND は条件、STMT は文、ZERO は return 文です。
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

// Site はミュータントを埋め込む 1 か所(1 つの比較式、算術の式、if の条件、文、return)です。
// コンパイルできるかどうかは置換先によらないので、外すときはこの単位で外します。
type Site struct {
	ID      int // この場所の最初のミュータントの ID
	PkgPath string
	File    string // 元ファイルの絶対パス
	Mutants []Mutant

	wraps []wrap // 包む範囲。return の結果が複数あるときは複数になる
	// skipCall は、Options.SkipCall で外す呼び出しの文(STMT)の、呼び出し先です(mutators.CallName。外さないなら空)。
	skipCall string
}

// wrap は、元ファイルの [start, end) を open と close で包む書き換えです。
// hasOp なら、[opOff, opEnd)(二項演算子)を "," に置き換えて、両辺をヘルパーの引数にします。
type wrap struct {
	start, end   int
	open, close  string
	hasOp        bool
	opOff, opEnd int
	// rank は、同じ範囲を包むものどうしの外側からの順です(小さいほど外側)。
	// return a < b のように、戻り値と比較が同じ範囲を包むことがあるためです。
	rank int
}

// 同じ範囲を包むときの外側からの順です。
const (
	rankStmt  = iota // 文の削除
	rankOuter        // return の結果、if の条件
	rankArith        // 算術
	rankCmp          // 比較
)

// rankRange は、map の range の式の包みの順です(ミュータントの包みとは同じ範囲にならない)。
const rankRange = rankOuter

// Options は New の設定です。
type Options struct {
	// Mutators は使う mutator の名前です(mutators.All の中から)。nil ならすべてを使います。
	Mutators []string
	// SkipFile が true を返すファイル(元ファイルの絶対パス)には、ミュータントを作りません(CLI の --exclude-files)。
	// 生成されたファイルを含む、パッケージのすべてのファイルについて呼びます。nil ならどれも外しません。
	SkipFile func(path string) bool
	// SkipCall が true を返す関数を呼ぶだけの文は、STMT で消しません(CLI の --skip-calls)。受け手か引数の式に副作用を
	// 持ち得るもの(関数の呼び出しとチャネルの受信)がある文は、合っても STMT を作ります。nil ならどれも外しません。
	SkipCall func(*types.Func) bool
}

func (o Options) use(name string) bool {
	return o.Mutators == nil || slices.Contains(o.Mutators, name)
}

// Instrumenter は、ミュータントの ID を決めたあと、選んだ変異の場所だけを埋め込んだファイルを
// 何度でも書き出せるようにします。ID は書き出し方によらず変わりません。
type Instrumenter struct {
	Sites   []*Site
	Mutants []Mutant
	// Ignored は、ソースの注釈(//gomutator:ignore)で止めたミュータントと、Options.SkipCall で外した呼び出しの文の
	// STMT(Call のあるもの)です。Mutants には入れません(判定しない)。場所のミュータントがすべて止まったら、その
	// 場所は Sites にも入れず、埋め込みません。一部だけなら、場所を埋め込み、止めたミュータントは Site.Mutants に
	// 残します(ID は振ってあるので、ソースの順に並べられる)。Notices は、注釈の書き方の誤りなどの知らせです。
	Ignored []IgnoredMutant
	Notices []Notice
	// Filtered は、作ったミュータントの一部を、注釈で止めたパッケージです(runner は、--mutators で一部だけを使う
	// ときと同じく、前回の記録に併合して保存する)。Options.SkipFile と SkipCall で外しただけの
	// パッケージは入れません。
	Filtered map[string]bool
	// Excluded は、Options.SkipFile で外したファイルに作るはずだったミュータントです(判定せず、結果にも出さない。
	// 外した数を知らせるため。注釈は読まないので、注釈で止まるものも入る)。
	Excluded []Mutant
	files    []*srcFile
	pkgs     []*Package
}

type srcFile struct {
	pkg   int // pkgs の添字
	index int // パッケージ内のファイルの番号
	path  string
	src   []byte
	sites []*Site
	// ranges は、map の range の式を _gomutator_seq で包む書き換えです(ミュータントを持たない。mapRanges)。
	// rangesOff なら、Write で包みません(DropMapRanges)。
	ranges    []wrap
	rangesOff bool
}

// MapRanges は、いま包む map の range の数です。
func (in *Instrumenter) MapRanges() int {
	n := 0
	for _, f := range in.files {
		if !f.rangesOff {
			n += len(f.ranges)
		}
	}
	return n
}

// DropMapRanges は、パッケージ pkgPath(空なら全部)の map の range を、これからの Write で包まないようにします。
// 包んだビルドが失敗したときや、変異なしの実行が包んだときだけ落ちたときに、包みを外してビルドし直すために使います
// (runner)。外したものがなければ nil を、あれば、この呼び出しで外した包みを戻す関数を返します(外しても直らなかった
// ときに戻すため)。
func (in *Instrumenter) DropMapRanges(pkgPath string) (restore func()) {
	var off []*srcFile
	for _, f := range in.files {
		if len(f.ranges) > 0 && !f.rangesOff && (pkgPath == "" || in.pkgs[f.pkg].PkgPath == pkgPath) {
			f.rangesOff = true
			off = append(off, f)
		}
	}
	if len(off) == 0 {
		return nil
	}
	return func() {
		for _, f := range off {
			f.rangesOff = false
		}
	}
}

// New は pkgs のすべての変異の場所を調べて、ミュータントの ID を 0 から順に振ります。
// 元ファイルは読むだけです。
func New(pkgs []*Package, opts Options) (*Instrumenter, error) {
	in := &Instrumenter{pkgs: pkgs, Filtered: map[string]bool{}}
	nextID := 0
	for pi, p := range pkgs {
		if err := checkCollisions(p); err != nil {
			return nil, err
		}
		scopeNames := map[string]int{} // 同じ名前のスコープ(init の複数定義など)を区別する
		for fi, f := range p.Files {
			path := p.Fset.File(f.Pos()).Name()
			// 生成されたファイルにも呼ぶ(パターンが当たったかを、呼ぶ側が数えるため)。
			excluded := opts.SkipFile != nil && opts.SkipFile(path)
			if ast.IsGenerated(f) {
				continue
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			sites, err := planFile(p, f, src, &nextID, scopeNames, opts)
			if err != nil {
				return nil, fmt.Errorf("%s の変換に失敗しました: %w", path, err)
			}
			if excluded {
				// 計画はしてから捨てる(ID と、同じ名前のスコープの番号を、除外の有無で変えないため)。注釈は読まない。
				// map の range の包みは残す(ほかのファイルのミュータントの感染の記録で、map の順を変えるため)。
				for _, s := range sites {
					in.Excluded = append(in.Excluded, s.Mutants...)
				}
				sites = nil
			}
			var dirs []*directive
			var notices []Notice
			if !excluded {
				dirs, notices = parseDirectives(f, p.Fset.File(f.Pos()), src)
			}
			sites, ignored, unused := ignoreSites(sites, dirs, opts.Mutators == nil)
			in.Ignored = append(in.Ignored, ignored...)
			in.Notices = append(append(in.Notices, notices...), unused...)
			// 外す呼び出しの文は、注釈の照合のあとで、呼び出し先と一緒に Ignored にする(注釈が当たれば、注釈で止めた
			// ものにする。注釈が「止めるミュータントがない」にならないよう、照合は外す前のすべての場所で行う)。
			// Filtered にはしない(キャッシュに併合しない)。
			sites = slices.DeleteFunc(sites, func(s *Site) bool {
				if s.skipCall == "" {
					return false
				}
				for _, m := range s.Mutants {
					in.Ignored = append(in.Ignored, IgnoredMutant{Mutant: m, Call: s.skipCall})
				}
				return true
			})
			skip := map[int]bool{} // 注釈で止めたミュータントの ID。場所を埋め込んでも、判定しない
			for _, m := range ignored {
				skip[m.ID] = true
			}
			if len(ignored) > 0 {
				in.Filtered[p.PkgPath] = true
			}
			ranges := mapRanges(p, f)
			if len(sites) == 0 && len(ranges) == 0 {
				continue
			}
			if len(sites) > 0 && p.GoVersion != "" && version.Compare("go"+p.GoVersion, minGoVersion) < 0 {
				return nil, fmt.Errorf("%s の go.mod の go が %s です。ミュータントの埋め込みにはジェネリクスを使うので、1.18 以上が必要です", p.PkgPath, p.GoVersion)
			}
			in.files = append(in.files, &srcFile{pkg: pi, index: fi, path: path, src: src, sites: sites, ranges: ranges})
			in.Sites = append(in.Sites, sites...)
			for _, s := range sites {
				// s.Mutants からは除かない(Write がパッケージの ID の範囲を s.Mutants から決めるため)。
				for _, m := range s.Mutants {
					if !skip[m.ID] {
						in.Mutants = append(in.Mutants, m)
					}
				}
			}
		}
	}
	// map の range だけのファイルは、ミュータントのあるパッケージ(ランタイムファイルを足す)のものだけを残す。
	withSites := map[int]bool{}
	for _, f := range in.files {
		if len(f.sites) > 0 {
			withSites[f.pkg] = true
		}
	}
	in.files = slices.DeleteFunc(in.files, func(f *srcFile) bool { return !withSites[f.pkg] })
	return in, nil
}

// mapRanges は、ファイル f の map の range の式を _gomutator_seq で包む書き換えを返します。記録のモードで、
// map の range の順をキーの昇順と降順に変えた回を取るためです。
// 次のものは包みません。
//
//   - ファイルの言語のバージョンが go1.23 より前(range over func を使えない)。
//   - range の式の型が map でない(型パラメーターを含む)。
//   - 本体に defer がある(包むと本体が関数になり、defer の割り当てが増えることがある)。
//   - 本体が関数の境目を見る(seesFrame。組み込みの recover と、呼び出し元やスタックを見る runtime の関数)。
func mapRanges(p *Package, f *ast.File) []wrap {
	v := ""
	if p.GoVersion != "" {
		v = "go" + p.GoVersion
	}
	if p.Info != nil && p.Info.FileVersions != nil {
		if fv := p.Info.FileVersions[f]; fv != "" {
			v = fv
		}
	}
	if v == "" || version.Compare(v, mapOrderGoVersion) < 0 || p.Info == nil {
		return nil
	}
	tf := p.Fset.File(f.Pos())
	var out []wrap
	ast.Inspect(f, func(n ast.Node) bool {
		r, ok := n.(*ast.RangeStmt)
		if !ok {
			return true
		}
		t := p.Info.TypeOf(r.X)
		if t == nil {
			return true
		}
		if _, tp := t.(*types.TypeParam); tp {
			return true
		}
		if _, isMap := t.Underlying().(*types.Map); !isMap || seesFrame(p.Info, r.Body) {
			return true
		}
		out = append(out, wrap{start: tf.Offset(r.X.Pos()), end: tf.Offset(r.X.End()), rank: rankRange, open: identSeq + "(", close: ")"})
		return true
	})
	return out
}

// seesFrame は、本体 b が(関数リテラルの中を除いて)、包むと変わる関数の境目を見るかを返します。包むと本体は
// 別の関数(range over func の yield)になるので、次のものは意味が変わります。
//
//   - defer: 本体の関数を抜けるときに動く(割り当ても増えることがある)。
//   - 組み込みの recover: defer した関数から直接呼ばないと nil を返すので、包むと recover できず、panic が外に出る。
//     変異なしの実行では panic が起きないので、unwrapMapRanges の逃げ道でも見つからず、ミュータントが panic させた
//     ときだけ Killed が増える。
//   - 呼び出し元やスタックを見る runtime.Caller、runtime.Callers、runtime.Stack、runtime/debug.Stack、
//     runtime/debug.PrintStack: 間に関数が入る。
//
// ほかの関数の中でこれらを呼ぶ形(呼び出しの深さを渡すヘルパーなど)は、静的には見つけられないので包みます(変異なしの
// 実行で落ちれば unwrapMapRanges が外す)。
func seesFrame(info *types.Info, b *ast.BlockStmt) bool {
	found := false
	ast.Inspect(b, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.DeferStmt:
			found = true
		case *ast.CallExpr:
			found = found || framed(info, n.Fun)
		}
		return !found
	})
	return found
}

// framedFuncs は、呼び出し元やスタックを見る関数です(seesFrame)。
var framedFuncs = map[string]bool{
	"runtime.Caller": true, "runtime.Callers": true, "runtime.Stack": true,
	"runtime/debug.Stack": true, "runtime/debug.PrintStack": true,
}

// framed は、呼び出す関数 fun が、組み込みの recover か、framedFuncs の関数かを返します。
func framed(info *types.Info, fun ast.Expr) bool {
	var id *ast.Ident
	switch f := ast.Unparen(fun).(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	default:
		return false
	}
	switch obj := info.Uses[id].(type) {
	case *types.Builtin:
		return obj.Name() == "recover"
	case *types.Func:
		return obj.Pkg() != nil && framedFuncs[obj.Pkg().Path()+"."+obj.Name()]
	}
	return false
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

// span は変換後のファイルで、1 つの包みが占める範囲 [start, end) です。
type span struct {
	start, end int
	rank       int
	site       *Site
}

// inner は、s が b より内側の包みかを返します(幅が狭いか、同じ幅で rank が大きい)。
func (s *span) inner(b *span) bool {
	ws, wb := s.end-s.start, b.end-b.start
	return ws < wb || (ws == wb && s.rank > b.rank)
}

// Write は、include が true を返す変異の場所だけを埋め込んだファイルを outDir に書き出します。
// 変異の場所のあるパッケージには、埋め込む場所が 1 つもなくてもランタイムファイルを足します。
// outDir は空のディレクトリにしてください(前の書き出しのファイルを残さないため)。
func (in *Instrumenter) Write(outDir string, include func(*Site) bool) (*Output, error) {
	out := &Output{Overlay: map[string]string{}, files: map[string]*outFile{}}
	// パッケージごとのミュータントの ID の範囲(ランタイムの記録のモードの配列)。ID はパッケージの順に振るので連続する。
	first, end := map[int]int{}, map[int]int{}
	for _, f := range in.files {
		for _, s := range f.sites {
			for _, m := range s.Mutants {
				if lo, ok := first[f.pkg]; !ok || m.ID < lo {
					first[f.pkg] = m.ID
				}
				end[f.pkg] = max(end[f.pkg], m.ID+1)
			}
		}
	}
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
			if err := os.WriteFile(rt, RuntimeSource(p.Name, first[f.pkg], end[f.pkg]-first[f.pkg]), 0o644); err != nil {
				return nil, err
			}
			out.Overlay[filepath.Join(p.Dir, RuntimeFileName)] = rt
		}
		var sites []*Site
		for _, s := range f.sites {
			if include == nil || include(s) {
				sites = append(sites, s)
			}
		}
		var ranges []wrap
		if !f.rangesOff {
			ranges = f.ranges
		}
		if len(sites) == 0 && len(ranges) == 0 {
			continue
		}
		content, spans := applySites(f.src, sites, ranges)
		dst := filepath.Join(pkgOut, fmt.Sprintf("f%d_%s", f.index, filepath.Base(f.path)))
		if err := os.WriteFile(dst, content, 0o644); err != nil {
			return nil, err
		}
		out.Overlay[f.path] = dst
		out.files[normPath(dst)] = &outFile{content: content, spans: spans}
	}
	return out, nil
}

// SiteAt は、変換後のファイル file の line 行 col 列(1 から数える、バイト単位)を含む変異の場所のうち、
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
		if sp.start <= off && off < sp.end && (best == nil || sp.inner(best)) {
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
func Instrument(pkgs []*Package, outDir string, opts Options) (*Result, error) {
	in, err := New(pkgs, opts)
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

// planFile はファイル f の埋め込む場所を調べ、ID を振った Site の一覧を返します。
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
		sites = append(sites, planScope(p, tf, src, sc, nextID, opts)...)
	}
	return sites, nil
}

// planner はスコープ 1 つの中の埋め込む場所を調べます。
type planner struct {
	p      *Package
	tf     *token.File
	src    []byte
	sc     identity.Scope
	paths  map[ast.Node]string
	nextID *int
	opts   Options
	sites  []*Site
	funcs  []*ast.FuncType // 囲んでいる関数(関数リテラルを含む)のシグネチャ。内側ほど後ろ
}

// planScope はスコープ sc の中の埋め込む場所を調べます。
func planScope(p *Package, tf *token.File, src []byte, sc identity.Scope, nextID *int, opts Options) []*Site {
	pl := &planner{p: p, tf: tf, src: src, sc: sc, paths: identity.Paths(sc.Node), nextID: nextID, opts: opts}
	var stack []ast.Node
	ast.Inspect(sc.Node, func(n ast.Node) bool {
		if n == nil {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			switch top.(type) {
			case *ast.FuncDecl, *ast.FuncLit:
				pl.funcs = pl.funcs[:len(pl.funcs)-1]
			}
			return true
		}
		stack = append(stack, n)
		switch n := n.(type) {
		case *ast.FuncDecl:
			pl.funcs = append(pl.funcs, n.Type)
		case *ast.FuncLit:
			pl.funcs = append(pl.funcs, n.Type)
		case *ast.BlockStmt:
			pl.stmts(n.List)
		case *ast.CaseClause:
			pl.stmts(n.Body)
		case *ast.CommClause:
			pl.stmts(n.Body)
		case *ast.IfStmt:
			pl.cond(n.Cond)
		case *ast.ForStmt:
			if n.Cond != nil {
				pl.cond(n.Cond)
			}
		case *ast.AssignStmt:
			pl.assign(n)
		case *ast.ReturnStmt:
			pl.zero(n)
		case *ast.BinaryExpr:
			pl.binary(n)
		}
		return true
	})
	return pl.sites
}

// add は、ID を振ったミュータントを持つ Site を作って足します。node は MutantKey の AST パスと
// 位置に使うノード、pos はカバレッジと表示に使う位置、[pos, end) はレポートで置き換えた範囲として
// 示す範囲(演算子、条件、文、return)、[from, to] は --since に使う範囲です。
func (pl *planner) add(node ast.Node, pos, end token.Pos, from, to token.Pos, mutator string, pairs [][2]string, wraps []wrap) *Site {
	s := &Site{ID: *pl.nextID, PkgPath: pl.p.PkgPath, File: pl.tf.Name(), wraps: wraps}
	position, endPosition := pl.tf.PositionFor(pos, false), pl.tf.PositionFor(end, false)
	for _, pr := range pairs {
		s.Mutants = append(s.Mutants, Mutant{
			ID:          *pl.nextID,
			Site:        s.ID,
			Key:         identity.MutantKey(pl.p.PkgPath, pl.sc.Name, pl.paths[node], mutator, pr[0], pr[1]),
			Scope:       pl.sc.Name,
			ScopeHash:   pl.sc.Hash,
			PkgPath:     pl.p.PkgPath,
			File:        pl.tf.Name(),
			Pos:         position,
			End:         endPosition,
			StartLine:   pl.tf.Line(from),
			EndLine:     pl.tf.Line(to),
			Mutator:     mutator,
			Original:    pr[0],
			Replacement: pr[1],
		})
		*pl.nextID++
	}
	pl.sites = append(pl.sites, s)
	return s
}

func (pl *planner) off(pos token.Pos) int { return pl.tf.Offset(pos) }

// opEndPos は、pos から始まる演算子 op の直後の位置を返します。
func opEndPos(pos token.Pos, op token.Token) token.Pos { return pos + token.Pos(len(op.String())) }

// binary は比較(ROR)と算術(AOR)の式を調べます。
// 順序のある型の比較は _gomutator_cmp(id, op, a , b) で包み、それ以外の == と != は
// ((a == b) != _gomutator_on(id)) にします。順序のある型の比較の結果が名前付きの bool 型として使われる
// 場所は、(_gomutator_cmp(id, op, a , b) == true) にして、結果を型の決まっていない bool に戻します。
func (pl *planner) binary(e *ast.BinaryExpr) {
	start, end := pl.off(e.X.Pos()), pl.off(e.Y.End())
	opOff := pl.off(e.OpPos)
	opEnd := opOff + len(e.Op.String())
	if pl.opts.use(mutators.RORName) {
		if ms, kind := mutators.ROR(e, pl.p.Info); len(ms) > 0 {
			pairs := make([][2]string, len(ms))
			for i, m := range ms {
				pairs[i] = [2]string{m.Original.String(), m.Replacement.String()}
			}
			id := *pl.nextID
			w := wrap{
				start: start, end: end, hasOp: true, opOff: opOff, opEnd: opEnd, rank: rankCmp,
				open: fmt.Sprintf("%s(%d, %d, ", identCmp, id, mutators.OpIndex(e.Op)), close: ")",
			}
			switch {
			case kind == mutators.ROREquality:
				// 元の比較をその場で実行し、有効なら結果を反転する。両辺の型と評価の順は元のままで、
				// 結果は型の決まっていない bool なので、名前付きの bool 型の場所でもビルドできる。
				w = wrap{start: start, end: end, rank: rankCmp, open: "((", close: fmt.Sprintf(") != %s(%d))", identOn, id)}
			case !mutators.ResultIsBool(pl.p.Info.TypeOf(e)):
				// 結果が名前付きの bool 型(type MyBool bool)として使われている。bool を返すヘルパーの
				// 結果を true と比べ、型の決まっていない bool に戻す(比較の結果は型の決まっていない bool)。
				w.open = "(" + w.open
				w.close = ") == true)"
			}
			pl.add(e, e.OpPos, opEndPos(e.OpPos, e.Op), e.X.Pos(), e.Y.End(), mutators.RORName, pairs, []wrap{w})
			return
		}
	}
	if pl.opts.use(mutators.AORName) {
		if m, kind, ok := mutators.AOR(e, pl.p.Info); ok {
			helper := identIArith
			if kind == mutators.ArithFloat {
				helper = identFArith
			}
			id := *pl.nextID
			pl.add(e, e.OpPos, opEndPos(e.OpPos, e.Op), e.X.Pos(), e.Y.End(), mutators.AORName, [][2]string{{m.Original.String(), m.Replacement.String()}}, []wrap{{
				start: start, end: end, hasOp: true, opOff: opOff, opEnd: opEnd, rank: rankArith,
				open: fmt.Sprintf("%s(%d, %d, ", helper, id, mutators.ArithIndex(e.Op)), close: ")",
			}})
		}
	}
}

// assign は代入演算子の文(x += y など)の演算子を置き換える場所(AOR)を調べます。
// x += y を _gomutator_iassign(id, op, &x , y) にします。左辺のアドレスを渡すので、左辺の添字や
// ポインターの参照は 1 回しか評価しません。文の位置にも、for の後処理や if の初期化の位置にも置けます。
func (pl *planner) assign(s *ast.AssignStmt) {
	if !pl.opts.use(mutators.AORName) {
		return
	}
	m, kind, ok := mutators.AORAssign(s, pl.p.Info)
	if !ok {
		return
	}
	helper := identIAssign
	if kind == mutators.ArithFloat {
		helper = identFAssign
	}
	op, _ := mutators.AssignOp(s.Tok)
	opOff := pl.off(s.TokPos)
	id := *pl.nextID
	pl.add(s, s.TokPos, opEndPos(s.TokPos, s.Tok), s.Pos(), s.End(), mutators.AORName, [][2]string{{m.Original.String(), m.Replacement.String()}}, []wrap{{
		start: pl.off(s.Pos()), end: pl.off(s.End()), hasOp: true, opOff: opOff, opEnd: opOff + len(s.Tok.String()), rank: rankArith,
		open: fmt.Sprintf("%s(%d, %d, &", helper, id, mutators.ArithIndex(op)), close: ")",
	}})
}

// cond は if と for の条件を true と false にする場所(COND)を調べます。
func (pl *planner) cond(c ast.Expr) {
	if !pl.opts.use(mutators.CondName) || !mutators.CondTarget(c, pl.p.Info) {
		return
	}
	id := *pl.nextID
	pl.add(c, c.Pos(), c.End(), c.Pos(), c.End(), mutators.CondName, [][2]string{{"条件", "true"}, {"条件", "false"}}, []wrap{{
		start: pl.off(c.Pos()), end: pl.off(c.End()), rank: rankOuter,
		open: fmt.Sprintf("%s(%d, ", identCond, id), close: ")",
	}})
}

// stmts は、ブロックと case の本体に並ぶ文のうち、削除する場所(STMT)を調べます。
// 文は if _gomutator_on(id) {} else { 元の文 } で包みます。クロージャは使いません。
func (pl *planner) stmts(list []ast.Stmt) {
	if !pl.opts.use(mutators.StmtName) {
		return
	}
	for _, s := range list {
		if !mutators.StmtTarget(s, pl.p.Info) {
			continue
		}
		id := *pl.nextID
		site := pl.add(s, s.Pos(), s.End(), s.Pos(), s.End(), mutators.StmtName, [][2]string{{"文", "削除"}}, []wrap{{
			start: pl.off(s.Pos()), end: pl.off(s.End()), rank: rankStmt,
			open: fmt.Sprintf("if %s(%d) {} else { ", identOn, id), close: " }",
		}})
		// 外す呼び出しも、場所を作って ID を振る(外すかどうかで、ほかのミュータントの ID を変えないため)。受け手か
		// 引数の式に副作用を持ち得るもの(関数の呼び出しとチャネルの受信)があれば外さない(消すとその副作用も消え、
		// テストが見分けられるため)。
		if es, ok := s.(*ast.ExprStmt); ok && pl.opts.SkipCall != nil {
			if call, ok := ast.Unparen(es.X).(*ast.CallExpr); ok {
				if f := mutators.Callee(call, pl.p.Info); f != nil && pl.opts.SkipCall(f) && mutators.PureOperands(call, pl.p.Info) {
					site.skipCall = mutators.CallName(f)
				}
			}
		}
	}
}

// zero は、return の結果をすべてゼロ値にする場所(ZERO)を調べます。
//
// ゼロ値の型は、式から推論させずに、囲んでいる関数のシグネチャの結果の型を明示します。
// 推論させると、return 1(結果が float64)が型違いになり、具体型のポインターを返す
// error の関数では nil でない error が返るためです。名前付き結果の裸の return、多値の呼び出しを
// 1 つだけ返す return、すでに全部がゼロ値の return は外します。
func (pl *planner) zero(r *ast.ReturnStmt) {
	if !pl.opts.use(mutators.ZeroName) || len(r.Results) == 0 || len(pl.funcs) == 0 {
		return
	}
	ft := pl.funcs[len(pl.funcs)-1]
	if ft.Results == nil {
		return
	}
	var typs []string
	for _, f := range ft.Results.List {
		t := string(pl.src[pl.off(f.Type.Pos()):pl.off(f.Type.End())])
		n := max(len(f.Names), 1)
		for range n {
			typs = append(typs, t)
		}
	}
	if len(typs) != len(r.Results) {
		return
	}
	allZero := true
	for _, e := range r.Results {
		if !mutators.IsZeroValue(e, pl.p.Info) {
			allZero = false
		}
	}
	if allZero {
		return
	}
	id := *pl.nextID
	var wraps []wrap
	for i, e := range r.Results {
		wraps = append(wraps, wrap{
			start: pl.off(e.Pos()), end: pl.off(e.End()), rank: rankOuter,
			open: fmt.Sprintf("%s[%s](%d, ", identZero, typs[i], id), close: ")",
		})
	}
	pl.add(r, r.Pos(), r.End(), r.Pos(), r.End(), mutators.ZeroName, [][2]string{{"return", "ゼロ値"}}, wraps)
}

// edit はバイトオフセット off への挿入または置換です。
type edit struct {
	off, end int // 置き換える範囲 [off, end)。挿入なら off == end
	text     string
	// 同じ位置の挿入を並べるための値です。閉じ括弧を先、開き括弧を後に置き、入れ子では
	// 外側の開き括弧を前に、閉じ括弧を後に置きます。
	order int
	w     *wrap
	site  *Site
	kind  int // editOpen、editOp、editClose
}

const (
	editOpen = iota
	editOp
	editClose
)

// applySites は sites と、ミュータントを持たない包み extra(map の range)を包んだソースと、変換後のソースで各 Site の
// 包みが占める範囲を返します。書き換えは元のバイト列への挿入と置換だけで、改行を足さないので行番号は変わりません。
func applySites(src []byte, sites []*Site, extra []wrap) ([]byte, []span) {
	var edits []edit
	type group struct {
		site  *Site // nil は extra(spans に入れない)
		wraps []wrap
	}
	groups := make([]group, 0, len(sites)+1)
	for _, s := range sites {
		groups = append(groups, group{s, s.wraps})
	}
	groups = append(groups, group{nil, extra})
	for _, g := range groups {
		site := g.site
		for i := range g.wraps {
			w := &g.wraps[i]
			// 幅が広いほど、同じ幅なら rank が小さいほど外側。
			outer := (1<<30-(w.end-w.start))*8 + w.rank
			edits = append(edits,
				edit{off: w.start, end: w.start, text: w.open, order: outer, w: w, site: site, kind: editOpen},
				edit{off: w.end, end: w.end, text: w.close, order: -outer, w: w, site: site, kind: editClose},
			)
			if w.hasOp {
				edits = append(edits, edit{off: w.opOff, end: w.opEnd, text: ",", w: w, site: site, kind: editOp})
			}
		}
	}
	sort.SliceStable(edits, func(i, j int) bool {
		if edits[i].off != edits[j].off {
			return edits[i].off < edits[j].off
		}
		return edits[i].order < edits[j].order
	})
	var buf bytes.Buffer
	last := 0
	starts := map[*wrap]int{}
	var spans []span
	for _, e := range edits {
		buf.Write(src[last:e.off])
		if e.kind == editOpen {
			starts[e.w] = buf.Len()
		}
		buf.WriteString(e.text)
		if e.kind == editClose && e.site != nil {
			spans = append(spans, span{start: starts[e.w], end: buf.Len(), rank: e.w.rank, site: e.site})
		}
		last = e.end
	}
	buf.Write(src[last:])
	return buf.Bytes(), spans
}
