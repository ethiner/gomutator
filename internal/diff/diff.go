package diff

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// Range は新しい側(作業ツリー)の行の範囲 [Start, End] です。行は 1 から数えます。
type Range struct{ Start, End int }

// Changes はファイルごとの変更範囲です。
type Changes struct {
	Base  string             // 比べた基準のコミット(ref と HEAD の共通の祖先)
	files map[string][]Range // キーは正規化した絶対パス
	whole map[string]bool    // 未追跡のファイル(全行を変更とみなす)
}

// Intersects は、ファイル file(絶対パス)の start 行から end 行までが、変更範囲と交差するかを返します。
func (c *Changes) Intersects(file string, start, end int) bool {
	key := normPath(file)
	if c.whole[key] {
		return true
	}
	for _, r := range c.files[key] {
		if start <= r.End && r.Start <= end {
			return true
		}
	}
	return false
}

// Changed は、ref と HEAD の共通の祖先から作業ツリーまでの変更範囲を、dir の下について返します。
// 作業ツリーと比べるので、コミットしていない変更も含みます。git の管理外のファイル(未追跡で、
// 無視されていないもの)は、全行を変更とみなします。
//
// 利用者の git の設定に左右されないよう、色、外部の diff、名前変更の検出、パスの引用を切ります。
func Changed(ctx context.Context, dir, ref string) (*Changes, error) {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return nil, fmt.Errorf("--since の値が正しくありません: %q", ref)
	}
	if _, err := git(ctx, dir, "rev-parse", "--is-inside-work-tree"); err != nil {
		return nil, fmt.Errorf("%s は git のリポジトリの中ではありません: %w", dir, err)
	}
	commit, err := git(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("--since の %q をコミットとして解決できません: %w", ref, err)
	}
	commit = strings.TrimSpace(commit)
	base, err := git(ctx, dir, "merge-base", commit, "HEAD")
	if err != nil {
		return nil, fmt.Errorf("%q と HEAD の共通の祖先が見つかりません: %w", ref, err)
	}
	base = strings.TrimSpace(base)
	out, err := git(ctx, dir, "diff", "-U0", "--no-color", "--no-ext-diff", "--no-renames",
		"--src-prefix=a/", "--dst-prefix=b/", "--relative", base, "--")
	if err != nil {
		return nil, err
	}
	untracked, err := git(ctx, dir, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	c := &Changes{Base: base, files: map[string][]Range{}, whole: map[string]bool{}}
	rel, err := ParseDiff(out)
	if err != nil {
		return nil, err
	}
	for name, rs := range rel {
		key := normPath(filepath.Join(dir, filepath.FromSlash(name)))
		c.files[key] = append(c.files[key], rs...)
	}
	for _, name := range strings.Split(untracked, "\n") {
		if name = strings.TrimSpace(name); name != "" {
			c.whole[normPath(filepath.Join(dir, filepath.FromSlash(name)))] = true
		}
	}
	return c, nil
}

// git は dir で git を実行し、標準出力を返します。標準エラー(改行の警告など)は読みません。
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.quotepath=off"}, args...)...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("git %s が失敗しました: %s", strings.Join(args, " "), strings.TrimSpace(stderr.String()))
		}
		return "", fmt.Errorf("git を実行できませんでした: %w", err)
	}
	return string(out), nil
}

var hunkRE = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// ParseDiff は git diff -U0 の出力から、ファイル(「+++ b/」のあとのパス)ごとの新しい側の
// 変更範囲を取り出します。
//
// 削除だけの hunk(+c,0)は新しい側に行がないので、前後の行(c と c+1)に触れたものとして扱います。
// 少なく選ぶと、変えたコードを試さないことになるためです。削除したファイルは含めません。
func ParseDiff(out string) (map[string][]Range, error) {
	files := map[string][]Range{}
	cur := ""
	// inHeader は、ファイルの見出し(diff --git から最初の @@ まで)の中にいることを表します。
	// 追加した行の中身が「++ 」で始まると「+++ 」の行になるので、見出しの中でだけパスとして読む。
	inHeader := false
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		switch {
		case strings.HasPrefix(line, "diff --git "):
			cur, inHeader = "", true
		case inHeader && strings.HasPrefix(line, "+++ "):
			name := strings.TrimPrefix(line, "+++ ")
			if strings.HasPrefix(name, `"`) {
				u, err := strconv.Unquote(name)
				if err != nil {
					return nil, fmt.Errorf("diff のパスを読めません: %s", line)
				}
				name = u
			}
			if name == "/dev/null" {
				cur = ""
				continue
			}
			cur = strings.TrimPrefix(name, "b/")
		case strings.HasPrefix(line, "@@ ") && cur != "":
			inHeader = false
			m := hunkRE.FindStringSubmatch(line)
			if m == nil {
				return nil, fmt.Errorf("diff の hunk の見出しを読めません: %s", line)
			}
			start, _ := strconv.Atoi(m[1])
			count := 1
			if m[2] != "" {
				count, _ = strconv.Atoi(m[2])
			}
			r := Range{start, start + count - 1}
			if count == 0 {
				r = Range{max(start, 1), start + 1}
			}
			files[cur] = append(files[cur], r)
		}
	}
	return files, sc.Err()
}

func normPath(p string) string {
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}
