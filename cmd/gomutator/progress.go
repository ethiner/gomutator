package main

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ethiner/gomutator/internal/runner"
)

// 進み具合の表示です。標準エラーに出すので、--format json の標準出力は汚しません。
//
//   - 標準エラーが端末なら、1 行を毎秒書き直します(\r で行の頭に戻る。色などのエスケープは使わない)。結果や警告を
//     出す前に消します。
//   - 端末でなければ(CI のログ、パイプ、Git Bash の mintty)、初めの 30 秒は何も出しません(すぐ終わる実行では、標準
//     エラーに何も出さない)。そのあとは、作業をするパッケージを始めたときに 1 行と、30 秒ごとに 1 行を出します。前回の
//     結果を 1 段目で使い回すパッケージは出しません。行の頭は「gomutator 進み具合: 」にして、エラーや警告の行
//     (gomutator: )と分けます(ログを ^gomutator: で探すときに混ざらない)。
//   - 環境変数 CI が空でないときと TERM=dumb のときは、標準エラーが端末でも、端末でないときの出し方にします(PTY を
//     割り当てる CI では、書き直す行がログに積もるため)。
const (
	progressTick = time.Second
	progressBeat = 30 * time.Second
	// progressPrefix は、端末でないときの行の頭です。
	progressPrefix = "gomutator 進み具合: "
	// maxLineWidth は、端末の 1 行の幅です(80 桁の端末で折り返さないように 79。幅は調べない)。
	maxLineWidth = 79
)

// progressPrinter は、runner.Progress の状態を w に出します。
type progressPrinter struct {
	w     io.Writer
	p     *runner.Progress
	tty   bool
	beat  time.Duration // 端末でないときに、同じ状態を出し直す間隔
	quiet time.Duration // 端末でないときに、初めに何も出さない間

	stop, done chan struct{}
	stopOnce   sync.Once     // Stop を 2 回呼んでも、stop を 1 度だけ閉じる
	lastWidth  int           // 端末: 前に書いた行の幅
	shownSeq   int           // 端末でない: 最後に始まりの行を出したパッケージ(ProgressState.Seq)
	lastPrint  time.Duration // 端末でない: 最後に行を出した経過時間
}

// isTerminal は、w が端末(文字デバイス)かを返します。golang.org/x/term を使わないので、Windows のコンソールと Unix の
// 端末は文字デバイスとして見分けます。Git Bash の mintty はパイプなので、端末でないとみなします。
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// plainEnv は、環境変数から、端末でも行を書き直さないときかを返します(CI が空でない、または TERM=dumb)。
func plainEnv(getenv func(string) string) bool {
	return getenv("CI") != "" || getenv("TERM") == "dumb"
}

// startProgress は、p の状態を w に出し始めます。Stop で止めます。
func startProgress(w io.Writer, p *runner.Progress) *progressPrinter {
	pp := &progressPrinter{w: w, p: p, tty: isTerminal(w) && !plainEnv(os.Getenv), beat: progressBeat, quiet: progressBeat,
		stop: make(chan struct{}), done: make(chan struct{})}
	go pp.loop()
	return pp
}

func (pp *progressPrinter) loop() {
	defer close(pp.done)
	ticker := time.NewTicker(progressTick)
	defer ticker.Stop()
	for {
		select {
		case <-pp.stop:
			io.WriteString(pp.w, pp.clear())
			return
		case <-ticker.C:
			if out := pp.render(pp.p.State()); out != "" {
				io.WriteString(pp.w, out)
			}
		}
	}
}

// Stop は、表示を止め、端末なら行を消します。nil なら何もしません。戻ったあとは w に書きません。2 回呼んでもかまいません。
func (pp *progressPrinter) Stop() {
	if pp == nil {
		return
	}
	pp.stopOnce.Do(func() { close(pp.stop) })
	<-pp.done
}

// render は、状態 s のときに書くものを返します(書くものがなければ空)。
func (pp *progressPrinter) render(s runner.ProgressState) string {
	if pp.tty {
		line := fitLine(s)
		w := displayWidth(line)
		pad := max(pp.lastWidth-w, 0)
		pp.lastWidth = w
		return "\r" + line + strings.Repeat(" ", pad)
	}
	if s.Elapsed < pp.quiet {
		// 初めの間は出さない(ここで始まったパッケージは、間が過ぎたときに始まりの行として出す)。
		return ""
	}
	switch {
	case s.Seq != pp.shownSeq && s.Phase != "" && s.Index > 0:
		// 作業をするパッケージの始まり(段階が書かれたら、1 段目で使い回していない)。
		pp.shownSeq, pp.lastPrint = s.Seq, s.Elapsed
		return fmt.Sprintf(progressPrefix+"[%d/%d] %s のミュータント %d 個を判定します(経過 %s)\n",
			s.Index, s.Packages, s.Package, s.Mutants, elapsedText(s.Elapsed))
	case s.Elapsed-pp.lastPrint >= pp.beat:
		pp.lastPrint = s.Elapsed
		if s.Index == 0 {
			return fmt.Sprintf(progressPrefix+"%s(経過 %s)\n", cmp.Or(s.Phase, "準備"), elapsedText(s.Elapsed))
		}
		return fmt.Sprintf(progressPrefix+"[%d/%d] %s %s、起動 %d 回(経過 %s)\n",
			s.Index, s.Packages, s.Package, phaseText(s, "前回の結果を確かめています"), s.Runs, elapsedText(s.Elapsed))
	}
	return ""
}

// clear は、端末の行を消すものを返します。端末でなければ空です。
func (pp *progressPrinter) clear() string {
	if !pp.tty || pp.lastWidth == 0 {
		return ""
	}
	return "\r" + strings.Repeat(" ", pp.lastWidth) + "\r"
}

// fitLine は、端末の 1 行です(maxLineWidth に収まるよう、長いパッケージのパスは頭を ... にする)。
func fitLine(s runner.ProgressState) string {
	tail := " " + elapsedText(s.Elapsed)
	if p := phaseText(s, ""); p != "" {
		tail = " " + p + tail
	}
	if s.Index == 0 {
		return truncate(cmp.Or(s.Phase, "準備")+" "+elapsedText(s.Elapsed), maxLineWidth)
	}
	head := fmt.Sprintf("[%d/%d] ", s.Index, s.Packages)
	pkg := s.Package
	if room := maxLineWidth - displayWidth(head) - displayWidth(tail); displayWidth(pkg) > room {
		if room < 8 {
			return truncate(head+pkg+tail, maxLineWidth)
		}
		// 頭を落とす(パスの終わりのほうが見分けやすい)。文字の途中で切らないよう、終わりから 1 文字ずつ幅を数える
		// (バイトで切っていたので、日本語などのパスで壊れた UTF-8 を出していた)。
		start, w := len(pkg), 0
		for start > 0 {
			r, size := utf8.DecodeLastRuneInString(pkg[:start])
			rw := displayWidth(string(r))
			if w+rw > room-3 {
				break
			}
			start, w = start-size, w+rw
		}
		pkg = "..." + pkg[start:]
	}
	return head + pkg + tail
}

// phaseText は、段階の表示です(判定は、組の終わった数と組の数を付ける)。段階がなければ none です。
func phaseText(s runner.ProgressState, none string) string {
	switch {
	case s.Phase == "":
		return none
	case s.Phase == "判定" && s.Batch > 0:
		return fmt.Sprintf("判定 %d/%d", s.Done, s.Batch)
	}
	return s.Phase
}

// elapsedText は、経過時間を秒に丸めた表示です(2m31s)。
func elapsedText(d time.Duration) string {
	return d.Round(time.Second).String()
}

// displayWidth は、s を端末に出したときの幅の見込みです。U+1100 より前の文字を 1 桁、それ以外(かな、漢字、全角の
// 記号など)を 2 桁と数えます(東アジアの幅の近似。多めに数えるほうに倒す)。
func displayWidth(s string) int {
	w := 0
	for _, r := range s {
		if r < 0x1100 {
			w++
		} else {
			w += 2
		}
	}
	return w
}

// truncate は、s を幅 width までで切ります。
func truncate(s string, width int) string {
	w := 0
	for i, r := range s {
		rw := displayWidth(string(r))
		if w+rw > width {
			return s[:i]
		}
		w += rw
	}
	return s
}
