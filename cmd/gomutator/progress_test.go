package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ethiner/gomutator/internal/runner"
)

func TestProgressTTY(t *testing.T) {
	pp := &progressPrinter{tty: true}
	s := runner.ProgressState{Packages: 12, Index: 2, Seq: 2, Package: "example.com/foo", Mutants: 120, Phase: "判定", Batch: 120, Done: 37, Elapsed: 151 * time.Second}
	if got, want := pp.render(s), "\r[2/12] example.com/foo 判定 37/120 2m31s"; got != want {
		t.Errorf("1 行目 = %q, want %q", got, want)
	}
	// 短くなった行は、前の行の残りを空白で消す。
	s.Phase, s.Elapsed = "ビルド", 152*time.Second
	got := pp.render(s)
	if want := "\r[2/12] example.com/foo ビルド 2m32s"; !strings.HasPrefix(got, want) || displayWidth(got[1:]) != displayWidth("[2/12] example.com/foo 判定 37/120 2m31s") {
		t.Errorf("2 行目 = %q, want %q のあとに空白(前の行の幅まで)", got, want)
	}
	// 段階のないパッケージ(1 段目で使い回す)と、パッケージの前。
	if got := pp.render(runner.ProgressState{Packages: 12, Index: 3, Package: "example.com/bar", Elapsed: time.Second}); !strings.HasPrefix(got, "\r[3/12] example.com/bar 1s") {
		t.Errorf("段階なし = %q", got)
	}
	if got := pp.render(runner.ProgressState{Phase: "読み込み", Elapsed: 2 * time.Second}); !strings.HasPrefix(got, "\r読み込み 2s") {
		t.Errorf("パッケージの前 = %q", got)
	}
	// 長いパッケージのパスは、頭を ... にして 79 桁に収める。
	long := runner.ProgressState{Packages: 120, Index: 100, Package: "example.com/" + strings.Repeat("abcdefghij/", 8) + "last", Phase: "カバレッジの測定", Elapsed: time.Hour}
	got = pp.render(long)
	line := strings.TrimRight(got[1:], " ")
	if displayWidth(line) > maxLineWidth || !strings.Contains(line, "...") || !strings.HasSuffix(line, "/last カバレッジの測定 1h0m0s") {
		t.Errorf("長い行 = %q(幅 %d)", line, displayWidth(line))
	}
	if got := pp.clear(); got != "\r"+strings.Repeat(" ", pp.lastWidth)+"\r" || pp.lastWidth == 0 {
		t.Errorf("消す = %q", got)
	}
}

// TestProgressPlain は、端末でないときの表示を確かめます。初めの 30 秒は何も出さず(短い実行では標準エラーに何も
// 出さない)、そのあとは、作業をするパッケージの始まりと 30 秒ごとに 1 行を出します。行の頭は
// エラーの行(gomutator: )と分けて「gomutator 進み具合: 」にします。
func TestProgressPlain(t *testing.T) {
	pp := &progressPrinter{beat: 30 * time.Second, quiet: 30 * time.Second}
	// 初めの 30 秒は、パッケージを始めても出さない。
	s := runner.ProgressState{Packages: 3, Index: 1, Seq: 1, Package: "example.com/a", Mutants: 40, Phase: "ビルド", Elapsed: 2 * time.Second}
	if got := pp.render(s); got != "" {
		t.Errorf("30 秒たつ前のパッケージの始まり = %q", got)
	}
	// 30 秒を過ぎたら、いまのパッケージを出す。
	s.Phase, s.Batch, s.Done, s.Runs, s.Elapsed = "判定", 30, 4, 9, 31*time.Second
	if got, want := pp.render(s), "gomutator 進み具合: [1/3] example.com/a のミュータント 40 個を判定します(経過 31s)\n"; got != want {
		t.Errorf("30 秒を過ぎた = %q, want %q", got, want)
	}
	// 1 段目で使い回すパッケージ(段階なし)は出さない。
	s = runner.ProgressState{Packages: 3, Index: 2, Seq: 2, Package: "example.com/b", Mutants: 5, Elapsed: 40 * time.Second}
	if got := pp.render(s); got != "" {
		t.Errorf("段階なし = %q", got)
	}
	s = runner.ProgressState{Packages: 3, Index: 3, Seq: 3, Package: "example.com/c", Mutants: 40, Phase: "ビルド", Elapsed: 42 * time.Second}
	if got, want := pp.render(s), "gomutator 進み具合: [3/3] example.com/c のミュータント 40 個を判定します(経過 42s)\n"; got != want {
		t.Errorf("パッケージの始まり = %q, want %q", got, want)
	}
	s.Phase, s.Batch, s.Done, s.Runs, s.Elapsed = "判定", 30, 4, 9, 60*time.Second
	if got := pp.render(s); got != "" {
		t.Errorf("前の行から 30 秒たつ前 = %q", got)
	}
	s.Elapsed = 73 * time.Second
	if got, want := pp.render(s), "gomutator 進み具合: [3/3] example.com/c 判定 4/30、起動 9 回(経過 1m13s)\n"; got != want {
		t.Errorf("30 秒ごと = %q, want %q", got, want)
	}
	if got := pp.render(s); got != "" {
		t.Errorf("続けて = %q", got)
	}
	if got := pp.clear(); got != "" {
		t.Errorf("TTY でないときに消す = %q", got)
	}
	// パッケージの前でも、30 秒を過ぎたら出す。
	pp = &progressPrinter{beat: 30 * time.Second, quiet: 30 * time.Second}
	if got, want := pp.render(runner.ProgressState{Phase: "読み込み", Elapsed: 31 * time.Second}), "gomutator 進み具合: 読み込み(経過 31s)\n"; got != want {
		t.Errorf("読み込み = %q, want %q", got, want)
	}
}

// TestStartProgressQuiet は、startProgress が、端末でない出し方に初めの 30 秒の間を付けることを確かめます(render の
// テストは progressPrinter を手で作るので、CLI の配線はここで見る)。
func TestStartProgressQuiet(t *testing.T) {
	var buf bytes.Buffer
	pp := startProgress(&buf, runner.NewProgress())
	defer pp.Stop()
	if pp.tty || pp.quiet != progressBeat || pp.beat != progressBeat {
		t.Errorf("端末 %v、初めの間 %s、間隔 %s; want false、%s、%s", pp.tty, pp.quiet, pp.beat, progressBeat, progressBeat)
	}
}

// TestPlainEnv は、CI(環境変数 CI が空でない)と TERM=dumb では、標準エラーが端末でも行を書き直さないことを
// 確かめます(PTY を割り当てる CI では、書き直す行がログに積もる)。
func TestPlainEnv(t *testing.T) {
	for _, c := range []struct {
		env  map[string]string
		want bool
	}{
		{map[string]string{}, false},
		{map[string]string{"TERM": "xterm-256color"}, false},
		{map[string]string{"CI": "true"}, true},
		{map[string]string{"CI": "1", "TERM": "xterm"}, true},
		{map[string]string{"TERM": "dumb"}, true},
	} {
		if got := plainEnv(func(k string) string { return c.env[k] }); got != c.want {
			t.Errorf("%v: plainEnv = %v, want %v", c.env, got, c.want)
		}
	}
}

func TestDisplayWidth(t *testing.T) {
	for s, want := range map[string]int{"abc": 3, "判定": 4, "[1/2] a 判定 1/2 1s": 19, "カバレッジ": 10, "、": 2} {
		if got := displayWidth(s); got != want {
			t.Errorf("displayWidth(%q) = %d, want %d", s, got, want)
		}
	}
}

// TestRunProgressFlag は、--no-progress で runner.Config.Progress を渡さないことと、ふだんは渡し、標準出力を
// 汚さないことを確かめます(dry-run では渡さない)。
func TestRunProgressFlag(t *testing.T) {
	t.Chdir(t.TempDir())
	var got runner.Config
	fake := func(_ context.Context, cfg runner.Config) (*runner.Report, error) {
		got = cfg
		return &runner.Report{DryRun: cfg.DryRun}, nil
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"run", "--format", "json", "./..."}, &stdout, &stderr, fake); code != 0 || got.Progress == nil {
		t.Fatalf("既定: 終了コード %d、Progress %v", code, got.Progress)
	}
	if !strings.HasPrefix(stdout.String(), "{") {
		t.Errorf("--format json の標準出力が JSON で始まりません: %q", stdout.String())
	}
	for _, args := range [][]string{{"run", "--no-progress", "./..."}, {"run", "--dry-run", "./..."}} {
		if code := run(args, &stdout, &stderr, fake); code != 0 || got.Progress != nil {
			t.Errorf("%q: 終了コード %d、Progress %v; want nil", args, code, got.Progress)
		}
	}
	if _, err := parseRunArgs([]string{"--no-progress=1"}); err == nil {
		t.Error("--no-progress=1 がエラーになりません")
	}
}

// TestFitLineNonASCII は、日本語などを含む長いパッケージのパスの頭を落とすとき、文字の途中で切らないことを
// 確かめます(バイトで切っていたので、端末に壊れた UTF-8 を出していた)。落としたあとも
// 79 桁に収まり、ほぼいっぱいまで使います(幅 2 の文字の分、1 桁空くことがある)。
func TestFitLineNonASCII(t *testing.T) {
	for n := 5; n < 15; n++ {
		for _, last := range []string{"pkg", "pkgx", "pkgxy"} {
			s := runner.ProgressState{Packages: 1, Index: 1, Package: "example.com/" + strings.Repeat("日本語/", n) + last, Phase: "ビルド", Elapsed: 10 * time.Second}
			line := fitLine(s)
			if full := "[1/1] " + s.Package + " ビルド 10s"; displayWidth(full) <= maxLineWidth {
				if line != full {
					t.Errorf("%d 個(%s): %q, want 落とさずに %q", n, last, line, full)
				}
				continue
			}
			w := displayWidth(line)
			if !utf8.ValidString(line) || w > maxLineWidth || w < maxLineWidth-1 || !strings.HasPrefix(line, "[1/1] ...") || !strings.HasSuffix(line, "/"+last+" ビルド 10s") {
				t.Errorf("%d 個(%s): %q(幅 %d、UTF-8 として正しい %v)", n, last, line, w, utf8.ValidString(line))
			}
		}
	}
}

// TestProgressStopTwice は、Stop を 2 回呼んでも止まらないことを確かめます(defer と
// 明示の呼び出しを重ねたときに、閉じたチャネルを閉じて panic していた)。
func TestProgressStopTwice(t *testing.T) {
	var buf bytes.Buffer
	pp := startProgress(&buf, runner.NewProgress())
	pp.Stop()
	pp.Stop()
}
