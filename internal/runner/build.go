package runner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/ethiner/gomutator/internal/instrument"
)

// maxBuilds は 1 回の Run で切り替え用のバイナリをビルドする回数の上限です。
// 原因の変異の場所を探すのが終わらないときに、いつまでも続けないためのものです。
const maxBuilds = 200

// reasonBisect は、二分探索で見つけた変異の場所を外すときの理由です。
const reasonBisect = "エラーの位置から特定できなかったので、二分探索で、ビルドを失敗させる変異の場所と特定しました"

// builder は、切り替え用のテストバイナリをビルドし、失敗したら原因の変異の場所(Site)を外してやり直します。
//
//  1. エラーの位置(変換後のファイルの行と列)を含む変異の場所を外す
//  2. 位置で特定できなければ、変異の場所を半分ずつ埋め込んでビルドし、原因を絞り込む(二分探索)
//
// どの変異の場所も埋め込まず、ランタイムファイルだけを足したビルドも失敗するなら、ミュータントのせいではないので、
// 探さずにエラーで止めます。ただし、map の range の包み(記録で map の順を変えるためのもの)が残っていれば、包みを
// 全部外してやり直します(包みはミュータントでないので、場所としては外せない)。そのとき、この呼び出しでエラーの位置から
// 外した変異の場所は戻します(包みが原因のエラーの位置を含む場所を、CompileError のまま残さないため)。
type builder struct {
	dir      string // go コマンドを実行するディレクトリ
	tmp      string
	in       *instrument.Instrumenter
	excluded map[int]string // 外した変異の場所の Site.ID → 理由
	tc       toolchain

	out     *instrument.Output // いまの overlay の中身
	overlay string             // いまの overlay.json のパス
	gen     int                // 書き出した回数(書き出し先のディレクトリを毎回分ける)
	builds  int
	// mapWarnings は、map の range の包みを外したときの警告です(runner が報告に入れる)。
	mapWarnings []string
	// mapDrops は、map の range の包みを外したままにした回数です(それより前にビルドしたバイナリには、外した包みが
	// 残る。testSource.mapDrops)。
	mapDrops int
}

// mapRangeBuildWarning は、map の range の包みのせいでビルドが失敗したので、包みを全部外したときの警告です。
func mapRangeBuildWarning(pkgPath string) string {
	return fmt.Sprintf("%s のテストバイナリは、map の range を包むとビルドできなかったので、どのパッケージの map の range も包まずにビルドしました"+
		"(感染の記録で map の順を変える回は、自然の順と同じになります)", pkgPath)
}

// regenerate は、外していない変異の場所をすべて埋め込んだ overlay を作り直します。
func (b *builder) regenerate() error {
	out, path, err := b.write(func(s *instrument.Site) bool {
		_, ex := b.excluded[s.ID]
		return !ex
	})
	if err != nil {
		return err
	}
	b.out, b.overlay = out, path
	return nil
}

// write は include が選んだ変異の場所だけを埋め込んだ overlay を、新しいディレクトリに書き出します。
func (b *builder) write(include func(*instrument.Site) bool) (*instrument.Output, string, error) {
	b.gen++
	out, err := b.in.Write(filepath.Join(b.tmp, "src", strconv.Itoa(b.gen)), include)
	if err != nil {
		return nil, "", err
	}
	path := filepath.Join(b.tmp, fmt.Sprintf("overlay-%d.json", b.gen))
	if err := instrument.WriteOverlay(path, out.Overlay); err != nil {
		return nil, "", err
	}
	return out, path, nil
}

// tryBuild は 1 回ビルドします。コンパイルエラーなら ok が false で、err は nil です。
func (b *builder) tryBuild(ctx context.Context, pkgPath, overlay, bin string) (ok bool, output string, err error) {
	if b.builds >= maxBuilds {
		return false, "", fmt.Errorf("ビルドの回数が上限(%d 回)に達したので止めます", maxBuilds)
	}
	b.builds++
	output, err = b.tc.buildSwitch(ctx, b.dir, pkgPath, overlay, bin)
	if errors.Is(err, errBuildFailed) {
		return false, output, nil
	}
	return err == nil, output, err
}

// build はパッケージ pkgPath の切り替え用のテストバイナリを bin に作ります。
// ビルドが失敗したら原因の変異の場所を外し、通るまでやり直します。
func (b *builder) build(ctx context.Context, pkgPath, bin string) error {
	var added []int // この呼び出しで外した変異の場所
	for {
		ok, output, err := b.tryBuild(ctx, pkgPath, b.overlay, bin)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if found := b.attribute(output); len(found) > 0 {
			for id, msg := range found {
				b.excluded[id] = msg
				added = append(added, id)
			}
			if err := b.regenerate(); err != nil {
				return err
			}
			continue
		}

		// 位置で特定できなかった。まず、ミュータントのせいかどうかを確かめる。
		trial := bin + ".trial" + filepath.Ext(bin)
		test := func(sites []*instrument.Site) (bool, error) {
			set := map[*instrument.Site]bool{}
			for _, s := range sites {
				set[s] = true
			}
			_, overlay, err := b.write(func(s *instrument.Site) bool { return set[s] })
			if err != nil {
				return false, err
			}
			ok, _, err := b.tryBuild(ctx, pkgPath, overlay, trial)
			return ok, err
		}
		ok, err = test(nil)
		if err != nil {
			return err
		}
		if !ok && b.in.DropMapRanges("") != nil {
			b.mapDrops++
			for _, id := range added {
				delete(b.excluded, id)
			}
			added = nil
			b.mapWarnings = append(b.mapWarnings, mapRangeBuildWarning(pkgPath))
			if err := b.regenerate(); err != nil {
				return err
			}
			continue
		}
		if !ok {
			return fmt.Errorf("%s: ミュータントを 1 つも埋め込まず、ランタイムファイル(%s)を足しただけでもビルドが失敗します。"+
				"テストファイルの識別子が %s で始まっていないか、go.mod の go が 1.18 以上かを確かめてください\n%s",
				pkgPath, instrument.RuntimeFileName, "_gomutator_", output)
		}
		var cands []*instrument.Site
		for _, s := range b.in.Sites {
			if _, ex := b.excluded[s.ID]; !ex {
				cands = append(cands, s)
			}
		}
		bad, err := bisect(cands, test)
		if err != nil {
			return err
		}
		if len(bad) == 0 {
			// 全部を埋め込むと失敗したのに、もう一度試すと通った。
			return fmt.Errorf("%s のテストバイナリのビルドが失敗しましたが、原因の変異の場所を特定できませんでした\n%s", pkgPath, output)
		}
		for _, s := range bad {
			b.excluded[s.ID] = reasonBisect
			added = append(added, s.ID)
		}
		if err := b.regenerate(); err != nil {
			return err
		}
	}
}

// errorLineRE はコンパイラのエラーの行(「パス:行:列: メッセージ」)です。
// Windows の絶対パスにはコロンが含まれるので、.go: までをパスとみなします。
var errorLineRE = regexp.MustCompile(`^(.+?\.go):(\d+):(\d+): (.+)$`)

// attribute はビルドの出力からエラーの位置を読み、その位置を含む変異の場所(まだ外していないもの)と、
// 最初のエラーメッセージを返します。
func (b *builder) attribute(output string) map[int]string {
	found := map[int]string{}
	for _, line := range strings.Split(output, "\n") {
		m := errorLineRE.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil {
			continue
		}
		path := m[1]
		if !filepath.IsAbs(path) {
			path = filepath.Join(b.dir, path)
		}
		ln, _ := strconv.Atoi(m[2])
		col, _ := strconv.Atoi(m[3])
		s := b.out.SiteAt(path, ln, col)
		if s == nil {
			continue
		}
		if _, ex := b.excluded[s.ID]; ex {
			continue
		}
		if _, dup := found[s.ID]; !dup {
			found[s.ID] = m[4]
		}
	}
	return found
}

// bisect は、ok(items) が false になる原因の要素を、半分ずつ試して絞り込みます。
// ok(空) は true である(要素のせいでしか失敗しない)ことを前提にします。
// ok(items) が true なら nil を返します。
//
// 半分ずつではどちらも通るのに、合わせると失敗するときは、その範囲をまとめて原因とみなします。
func bisect[T any](items []T, ok func([]T) (bool, error)) ([]T, error) {
	good, err := ok(items)
	if err != nil || good {
		return nil, err
	}
	return findBad(items, ok)
}

// findBad は、ok(items) が false だとわかっているときに原因を探します。
func findBad[T any](items []T, ok func([]T) (bool, error)) ([]T, error) {
	if len(items) <= 1 {
		return items, nil
	}
	mid := len(items) / 2
	left, right := items[:mid:mid], items[mid:]
	okL, err := ok(left)
	if err != nil {
		return nil, err
	}
	okR, err := ok(right)
	if err != nil {
		return nil, err
	}
	if okL && okR {
		return items, nil
	}
	var bad []T
	if !okL {
		b, err := findBad(left, ok)
		if err != nil {
			return nil, err
		}
		bad = append(bad, b...)
	}
	if !okR {
		b, err := findBad(right, ok)
		if err != nil {
			return nil, err
		}
		bad = append(bad, b...)
	}
	return bad, nil
}
