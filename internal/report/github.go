package report

import (
	"fmt"
	"io"
	"strings"

	"github.com/ethiner/gomutator/internal/runner"
)

// GitHub は結果を GitHub Actions のワークフローコマンドで書き出します。
//
// 検出できなかったミュータント(Survived と NoCoverage)を ::warning として、その位置に付けます。
// 最後にスコアの行を ::notice で出します。GitHub は 1 ステップの警告を 10 件までしか表示しないので、
// 全体の数はこの行で見ます。root はリポジトリのルートで、file= はそこからの相対パスにします。
func GitHub(w io.Writer, root string, rep *runner.Report) error {
	if rep.Since != "" {
		fmt.Fprintln(w, sinceLine(rep))
	}
	src := sources{}
	for _, r := range rep.Results {
		var msg string
		switch r.Status {
		case runner.Survived:
			tests := fmt.Sprintf("テスト %d 個", len(r.Tests))
			if r.AllTests {
				tests = "全テスト"
			}
			msg = fmt.Sprintf("%s %s → %s が生き残りました(%sがすべて通りました)", r.Mutator, r.Original, r.Replacement, tests)
		case runner.NoCoverage:
			msg = fmt.Sprintf("%s %s → %s は、どのテストも通らない位置にあります", r.Mutator, r.Original, r.Replacement)
		default:
			continue
		}
		b, err := src.read(r.Pos.Filename)
		if err != nil {
			return fmt.Errorf("レポートのためにソースを読めませんでした: %w", err)
		}
		fmt.Fprintf(w, "::warning file=%s,line=%d,col=%d,endLine=%d,endColumn=%d,title=%s::%s\n",
			escapeProperty(relPath(root, r.Pos.Filename)), r.Pos.Line, column(b, r.Pos), r.End.Line, column(b, r.End),
			escapeProperty("gomutator "+r.Status.String()), escapeData(msg))
	}
	fmt.Fprintf(w, "::notice title=gomutator::%s\n", escapeData(scoreLine(rep)))
	fmt.Fprintln(w, statsLine(rep))
	return nil
}

// escapeData はワークフローコマンドのメッセージをエスケープします。
func escapeData(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

// escapeProperty はワークフローコマンドのプロパティの値をエスケープします。
func escapeProperty(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C").Replace(s)
}
