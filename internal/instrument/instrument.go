package instrument

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"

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

// Mutant は埋め込んだ 1 つのミュータントです。
type Mutant struct {
	ID          int
	PkgPath     string
	File        string // 元ファイルの絶対パス
	Pos         token.Position
	Mutator     string
	Original    string
	Replacement string
}

// Package は変換の対象になる、型検査済みのパッケージです。
type Package struct {
	PkgPath string
	Name    string
	Dir     string
	Fset    *token.FileSet
	Files   []*ast.File // テストでないソースファイル
	Types   *types.Package
	Info    *types.Info
}

// Result は Instrument の結果です。
type Result struct {
	Mutants []Mutant
	// Overlay は元ファイルの絶対パスから、変換後のファイルの絶対パスへの対応です。
	// ランタイムファイルの追加も含みます。
	Overlay map[string]string
}

// Instrument は pkgs の全ミュータントを埋め込んだファイルを outDir に書き出します。
// ミュータントの ID は 0 から順に、全パッケージを通して振ります。元ファイルは読むだけです。
func Instrument(pkgs []*Package, outDir string) (*Result, error) {
	res := &Result{Overlay: map[string]string{}}
	nextID := 0
	for pi, p := range pkgs {
		if err := checkCollisions(p); err != nil {
			return nil, err
		}
		pkgOut := filepath.Join(outDir, fmt.Sprintf("p%d", pi))
		if err := os.MkdirAll(pkgOut, 0o755); err != nil {
			return nil, err
		}
		changed := false
		for fi, f := range p.Files {
			path := p.Fset.File(f.Pos()).Name()
			if ast.IsGenerated(f) {
				continue
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			out, mutants, err := instrumentFile(p, f, src, nextID)
			if err != nil {
				return nil, fmt.Errorf("%s の変換に失敗しました: %w", path, err)
			}
			if len(mutants) == 0 {
				continue
			}
			nextID += len(mutants)
			res.Mutants = append(res.Mutants, mutants...)
			dst := filepath.Join(pkgOut, fmt.Sprintf("f%d_%s", fi, filepath.Base(path)))
			if err := os.WriteFile(dst, out, 0o644); err != nil {
				return nil, err
			}
			res.Overlay[path] = dst
			changed = true
		}
		if !changed {
			continue
		}
		rt := filepath.Join(pkgOut, RuntimeFileName)
		if err := os.WriteFile(rt, RuntimeSource(p.Name), 0o644); err != nil {
			return nil, err
		}
		res.Overlay[filepath.Join(p.Dir, RuntimeFileName)] = rt
	}
	return res, nil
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

// edit はバイトオフセット off への挿入または置換です。
type edit struct {
	off, end int // 置き換える範囲 [off, end)。挿入なら off == end
	text     string
	// 同じ位置の挿入を並べるための値です。閉じ括弧を先、開き括弧を後に置きます。
	order int
}

func instrumentFile(p *Package, f *ast.File, src []byte, firstID int) ([]byte, []Mutant, error) {
	tf := p.Fset.File(f.Pos())
	if tf.Size() != len(src) {
		return nil, nil, fmt.Errorf("パースしたときとファイルの大きさが違います")
	}
	var edits []edit
	var mutants []Mutant
	id := firstID
	ast.Inspect(f, func(n ast.Node) bool {
		e, ok := n.(*ast.BinaryExpr)
		if !ok {
			return true
		}
		ms := mutators.ROR(e, p.Info)
		if len(ms) == 0 {
			return true
		}
		start := tf.Offset(e.X.Pos())
		opOff := tf.Offset(e.OpPos)
		end := tf.Offset(e.Y.End())
		pos := p.Fset.Position(e.OpPos)
		// 入れ子のとき、外側の式ほど開き括弧を前に、閉じ括弧を後に置く。
		width := end - start
		edits = append(edits,
			edit{off: start, end: start, text: fmt.Sprintf("%s(%d, %d, ", identCmp, id, mutators.OpIndex(e.Op)), order: 1<<30 - width},
			edit{off: opOff, end: opOff + len(e.Op.String()), text: ","},
			edit{off: end, end: end, text: ")", order: -(1<<30 - width)},
		)
		for _, m := range ms {
			mutants = append(mutants, Mutant{
				ID:          id,
				PkgPath:     p.PkgPath,
				File:        tf.Name(),
				Pos:         pos,
				Mutator:     m.Mutator,
				Original:    m.Original.String(),
				Replacement: m.Replacement.String(),
			})
			id++
		}
		return true
	})
	if len(edits) == 0 {
		return nil, nil, nil
	}
	return applyEdits(src, edits), mutants, nil
}

func applyEdits(src []byte, edits []edit) []byte {
	sort.SliceStable(edits, func(i, j int) bool {
		if edits[i].off != edits[j].off {
			return edits[i].off < edits[j].off
		}
		return edits[i].order < edits[j].order
	})
	var buf bytes.Buffer
	last := 0
	for _, e := range edits {
		buf.Write(src[last:e.off])
		buf.WriteString(e.text)
		last = e.end
	}
	buf.Write(src[last:])
	return buf.Bytes()
}

// RuntimeSource は、パッケージ pkgName に追加するランタイムファイルのソースを返します。
//
// _gomutator_cmp(id, op, a, b) は、ID が id から始まる 5 つのミュータントのどれかが有効なら
// 置き換え先の演算子で、そうでなければ元の演算子 op で a と b を比べます。
// 引数は呼び出しのときに 1 回だけ、左から順に評価されます。
func RuntimeSource(pkgName string) []byte {
	var table strings.Builder
	for _, op := range mutators.Comparisons {
		table.WriteString("\t{")
		for i, r := range mutators.RORReplacements(op) {
			if i > 0 {
				table.WriteString(", ")
			}
			fmt.Fprintf(&table, "%d", mutators.OpIndex(r))
		}
		fmt.Fprintf(&table, "}, // %s\n", op)
	}
	var cases strings.Builder
	for i, op := range mutators.Comparisons {
		fmt.Fprintf(&cases, "\tcase %d:\n\t\treturn a %s b\n", i, op)
	}
	return fmt.Appendf(nil, `// Code generated by gomutator. DO NOT EDIT.

package %[1]s

import (
	"os"
	"strconv"
)

var %[2]s = func() int {
	n, err := strconv.Atoi(os.Getenv(%[6]q))
	if err != nil {
		return -1
	}
	return n
}()

type %[3]s interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr |
		~float32 | ~float64 | ~string
}

var %[5]s = [%[7]d][%[8]d]int{
%[9]s}

func %[4]s[T %[3]s](id, op int, a, b T) bool {
	if d := %[2]s - id; d >= 0 && d < %[8]d {
		op = %[5]s[op][d]
	}
	switch op {
%[10]s	}
	panic("gomutator: 不明な演算子です")
}
`, pkgName, identActive, identOrdered, identCmp, identTable, EnvActive,
		len(mutators.Comparisons), len(mutators.Comparisons)-1, table.String(), cases.String())
}
