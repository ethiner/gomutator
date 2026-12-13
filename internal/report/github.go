package report

import (
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"

	"github.com/ethiner/gomutator/internal/runner"
)

// GitHub は結果を GitHub Actions のワークフローコマンドで書き出します。
//
// 検出できなかったミュータント(Survived と NoCoverage)を ::warning として、その位置に付けます。
// 最後にスコアの行を ::notice で出します。GitHub はアノテーションの表示数に上限があるので、
// 全体の数はこの行で見ます。
// 範囲が複数の行にわたるときは、列を付けません(GitHub は開始行と終了行が違うと列を受け付けない)。
// --since で 0 個のときは、その旨の 1 行と、--exclude-files で外した数の行(あれば)だけを出します(変更のたびに 0% の
// 通知を付けないため。外した数は、変更が外したファイルだけのときに、外れていることに気づけるように出す)。
func GitHub(w io.Writer, dir, dirFromRoot string, rep *runner.Report) error {
	if rep.Since != "" {
		if len(rep.Results) == 0 {
			fmt.Fprintln(w, noneLine(rep))
			silencedLines(w, rep) // 変更が、外したファイルだけのときも出す
			return nil
		}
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
			if r.Narrowed {
				// 一部のテストは実行していないので、「すべて通った」とは書かない。
				msg = fmt.Sprintf("%s %s → %s が生き残りました(%sのうち、記録で値が変わったものと速いものを実行して、どれも通りました。ほかは記録で値が変わらなかったので実行していません)",
					r.Mutator, r.Original, r.Replacement, tests)
			}
			if r.Uninfected {
				msg = fmt.Sprintf("%s %s → %s が生き残りました(%sが通りますが、記録した実行では、どのテストでも値が元と変わりませんでした。%s)",
					r.Mutator, r.Original, r.Replacement, tests, uninfectedHint)
			}
		case runner.NoCoverage:
			msg = fmt.Sprintf("%s %s → %s は、どのテストも通らない位置にあります", r.Mutator, r.Original, r.Replacement)
		default:
			continue
		}
		b, err := src.read(r.Pos.Filename)
		if err != nil {
			return fmt.Errorf("レポートのためにソースを読めませんでした: %w", err)
		}
		loc := fmt.Sprintf("line=%d,endLine=%d", r.Pos.Line, r.End.Line)
		if r.Pos.Line == r.End.Line {
			loc = fmt.Sprintf("line=%d,col=%d,endLine=%d,endColumn=%d", r.Pos.Line, column(b, r.Pos), r.End.Line, column(b, r.End))
		}
		file := filepath.ToSlash(r.Pos.Filename)
		if rel, err := filepath.Rel(dir, r.Pos.Filename); err == nil {
			if p := path.Join(dirFromRoot, filepath.ToSlash(rel)); filepath.IsLocal(p) {
				file = p
			}
		}
		fmt.Fprintf(w, "::warning file=%s,%s,title=%s::%s\n",
			escapeProperty(file), loc, escapeProperty("gomutator "+r.Status.String()), escapeData(msg))
	}
	fmt.Fprintf(w, "::notice title=gomutator::%s\n", escapeData(scoreLine(rep)))
	fmt.Fprintln(w, statsLine(rep))
	silencedLines(w, rep)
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
