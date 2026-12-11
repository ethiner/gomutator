package runner

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// fileExcluder は、--exclude-files(Config.ExcludeFiles)のパターンに合うファイルを選びます。
//
//   - / を含まないパターンは、ファイル名で比べます(*_gen.go、mock_*.go)。./ で始めると、/ を含むパターンです
//     (./main.go は、基準のディレクトリの main.go だけ)。
//   - / を含むパターンは、基準のディレクトリ(Config.Dir)からの相対パス(区切りは /)で比べます。** は 0 個以上の
//     ディレクトリに合います。/ で終わるパターンは、そのディレクトリの下のすべてのファイルです(dir/ は dir/** と同じ)。
//   - 要素ごとの比べ方は path.Match です。大文字と小文字は区別します。Windows では \ も区切りとして読みます。
type fileExcluder struct {
	dir      string
	patterns []filePattern
}

type filePattern struct {
	text     string   // 利用者が書いたもの(知らせに使う)
	segments []string // / で分けたもの。base なら 1 つ
	base     bool     // ファイル名で比べる
	used     bool
}

// newFileExcluder は、パターン patterns の fileExcluder を作ります。パターンがなければ nil です。
func newFileExcluder(dir string, patterns []string) (*fileExcluder, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	ex := &fileExcluder{dir: dir}
	for _, text := range patterns {
		p := filepath.ToSlash(text)
		if p == "" || path.IsAbs(p) || filepath.IsAbs(text) || filepath.VolumeName(text) != "" {
			return nil, fmt.Errorf("--exclude-files のパターンが正しくありません: %q(カレントディレクトリからの相対パスか、ファイル名で書いてください)", text)
		}
		// ファイル名で比べるかは、./ を外す前に決める(./main.go はカレントディレクトリの main.go だけ)。
		base := !strings.Contains(p, "/")
		if strings.HasSuffix(p, "/") {
			p += "**"
		}
		p = strings.TrimPrefix(p, "./")
		fp := filePattern{text: text, segments: strings.Split(p, "/"), base: base}
		for _, s := range fp.segments {
			if _, err := path.Match(s, ""); err != nil || s == "" || s == "." || s == ".." {
				return nil, fmt.Errorf("--exclude-files のパターンが正しくありません: %q(カレントディレクトリからの相対パスか、ファイル名で書いてください。.. と空の要素は使えません)", text)
			}
		}
		ex.patterns = append(ex.patterns, fp)
	}
	return ex, nil
}

// match は、ファイル file(絶対パス)がどれかのパターンに合うかを返します。合ったパターンを覚えます(unused のため)。
// すべてのパターンと比べるので、1 つのファイルに複数のパターンが合えば、どれも使ったことになります。
func (ex *fileExcluder) match(file string) bool {
	var rel []string
	if r, err := filepath.Rel(ex.dir, file); err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		rel = strings.Split(filepath.ToSlash(r), "/")
	}
	base := filepath.Base(file)
	matched := false
	for i := range ex.patterns {
		p := &ex.patterns[i]
		var ok bool
		if p.base {
			ok, _ = path.Match(p.segments[0], base)
		} else {
			ok = rel != nil && matchSegments(p.segments, rel)
		}
		if ok {
			p.used, matched = true, true
		}
	}
	return matched
}

// matchSegments は、/ で分けたパターン p が、/ で分けたパス s の全体に合うかを返します。** は 0 個以上の要素に合います。
func matchSegments(p, s []string) bool {
	if len(p) == 0 {
		return len(s) == 0
	}
	if p[0] == "**" {
		for i := 0; i <= len(s); i++ {
			if matchSegments(p[1:], s[i:]) {
				return true
			}
		}
		return false
	}
	if len(s) == 0 {
		return false
	}
	ok, _ := path.Match(p[0], s[0])
	return ok && matchSegments(p[1:], s[1:])
}

// unused は、どのファイルにも合わなかったパターンの知らせです(書き誤りに気づけるように)。
func (ex *fileExcluder) unused() []string {
	if ex == nil {
		return nil
	}
	var out []string
	for _, p := range ex.patterns {
		if !p.used {
			out = append(out, fmt.Sprintf("--exclude-files のパターン %s に当たるファイルがありません(/ を含むパターンはカレントディレクトリからの相対パスで、含まないパターンはファイル名で比べます。テストファイルと、対象のパッケージの外のファイルには当たりません)", p.text))
		}
	}
	return out
}
