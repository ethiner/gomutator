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

// Progress display. It goes to stderr, so it does not pollute the stdout of --format json.
//
//   - If stderr is a terminal, one line is rewritten every second (\r returns to the start of the
//     line; no escapes such as colors are used). It is cleared before results and warnings are
//     printed.
//   - Otherwise (CI logs, pipes, mintty of Git Bash), nothing is printed for the first 30 seconds,
//     so a run that finishes quickly prints nothing to stderr. After that, one line is printed when
//     work on a package starts and one every 30 seconds. Packages whose previous results are reused
//     in stage 1 are not printed. Lines start with "gomutator progress: ", which keeps them apart
//     from error lines ("gomutator: "), so searching a log for ^gomutator: does not match them.
//   - If the environment variable CI is not empty, or if TERM=dumb, the non-terminal style is used
//     even on a terminal (in a CI that allocates a PTY, the rewritten lines would pile up in the
//     log).
const (
	progressTick = time.Second
	progressBeat = 30 * time.Second
	// progressPrefix starts each line when stderr is not a terminal.
	progressPrefix = "gomutator progress: "
	// maxLineWidth is the width of the terminal line (79, so that it does not wrap on an 80-column
	// terminal; the actual width is not checked).
	maxLineWidth = 79
)

// progressPrinter prints the state of runner.Progress to w.
type progressPrinter struct {
	w     io.Writer
	p     *runner.Progress
	tty   bool
	beat  time.Duration // not a terminal: interval for printing the same state again
	quiet time.Duration // not a terminal: initial period with no output

	stop, done chan struct{}
	stopOnce   sync.Once     // closes stop only once even if Stop is called twice
	lastWidth  int           // terminal: width of the previous line
	shownSeq   int           // not a terminal: last package whose start line was printed (ProgressState.Seq)
	lastPrint  time.Duration // not a terminal: elapsed time when the last line was printed
}

// isTerminal reports whether w is a terminal (a character device). golang.org/x/term is not used,
// so Windows consoles and Unix terminals are recognized as character devices. mintty of Git Bash is
// a pipe and counts as not a terminal.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// plainEnv reports whether, judging by the environment variables, lines must not be rewritten even
// on a terminal (CI is not empty, or TERM=dumb).
func plainEnv(getenv func(string) string) bool {
	return getenv("CI") != "" || getenv("TERM") == "dumb"
}

// startProgress starts printing the state of p to w. Stop ends it.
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

// Stop ends the display and, on a terminal, clears the line. It does nothing on nil. After it
// returns, nothing is written to w. It may be called twice.
func (pp *progressPrinter) Stop() {
	if pp == nil {
		return
	}
	pp.stopOnce.Do(func() { close(pp.stop) })
	<-pp.done
}

// render returns what to write for the state s, or an empty string if there is nothing to write.
func (pp *progressPrinter) render(s runner.ProgressState) string {
	if pp.tty {
		line := fitLine(s)
		w := displayWidth(line)
		pad := max(pp.lastWidth-w, 0)
		pp.lastWidth = w
		return "\r" + line + strings.Repeat(" ", pad)
	}
	if s.Elapsed < pp.quiet {
		// Print nothing during the initial period (a package that started during it gets its start
		// line once the period is over).
		return ""
	}
	switch {
	case s.Seq != pp.shownSeq && s.Phase != "" && s.Index > 0:
		// Work on a package has started (once a phase is set, the package was not reused in stage
		// 1).
		pp.shownSeq, pp.lastPrint = s.Seq, s.Elapsed
		return fmt.Sprintf(progressPrefix+"[%d/%d] %s: mutants to evaluate: %d (elapsed %s)\n",
			s.Index, s.Packages, s.Package, s.Mutants, elapsedText(s.Elapsed))
	case s.Elapsed-pp.lastPrint >= pp.beat:
		pp.lastPrint = s.Elapsed
		if s.Index == 0 {
			return fmt.Sprintf(progressPrefix+"%s (elapsed %s)\n", cmp.Or(s.Phase, "preparing"), elapsedText(s.Elapsed))
		}
		return fmt.Sprintf(progressPrefix+"[%d/%d] %s: %s, launches: %d (elapsed %s)\n",
			s.Index, s.Packages, s.Package, phaseText(s, "checking previous results"), s.Runs, elapsedText(s.Elapsed))
	}
	return ""
}

// clear returns the text that clears the line on a terminal, and an empty string otherwise.
func (pp *progressPrinter) clear() string {
	if !pp.tty || pp.lastWidth == 0 {
		return ""
	}
	return "\r" + strings.Repeat(" ", pp.lastWidth) + "\r"
}

// fitLine returns the line for a terminal (the beginning of a long package path becomes ... so that
// the line fits in maxLineWidth).
func fitLine(s runner.ProgressState) string {
	tail := " " + elapsedText(s.Elapsed)
	if p := phaseText(s, ""); p != "" {
		tail = " " + p + tail
	}
	if s.Index == 0 {
		return truncate(cmp.Or(s.Phase, "preparing")+" "+elapsedText(s.Elapsed), maxLineWidth)
	}
	head := fmt.Sprintf("[%d/%d] ", s.Index, s.Packages)
	pkg := s.Package
	if room := maxLineWidth - displayWidth(head) - displayWidth(tail); displayWidth(pkg) > room {
		if room < 8 {
			return truncate(head+pkg+tail, maxLineWidth)
		}
		// Drop the beginning, because the end of a path is easier to recognize. The width is
		// counted one character at a time from the end so as not to cut in the middle of a
		// character (cutting by bytes used to produce broken UTF-8 for paths with Japanese and the
		// like).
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

// phaseText returns the text of the phase. It returns none if there is no phase. While evaluating, it has the
// number of finished mutants and the size of the batch, and if there are any, how many mutants wait for a
// confirmation (ProgressState.Confirming) and the share of the finished ones that were detected. Such a wait can
// be long, because these launches come one at a time, and the number of finished mutants hardly changes during it.
// The share is that of the batch so far, rounded down, so it can still change and is not the score of the report.
func phaseText(s runner.ProgressState, none string) string {
	switch {
	case s.Phase == "":
		return none
	case s.Phase == "evaluating" && s.Batch > 0:
		text := fmt.Sprintf("evaluating %d/%d", s.Done, s.Batch)
		if s.Confirming > 0 {
			text += fmt.Sprintf(" (%d to confirm)", s.Confirming)
		}
		if n := s.Killed + s.Survived; n > 0 {
			text += fmt.Sprintf(" %d%%", s.Killed*100/n)
		}
		return text
	}
	return s.Phase
}

// elapsedText returns the elapsed time rounded to seconds (2m31s).
func elapsedText(d time.Duration) string {
	return d.Round(time.Second).String()
}

// displayWidth returns the estimated width of s on a terminal. Characters below U+1100 count as 1
// column and all others (kana, kanji, full-width symbols, and so on) as 2 (an approximation of East
// Asian Width that errs toward overestimating).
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

// truncate cuts s to at most width columns.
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
