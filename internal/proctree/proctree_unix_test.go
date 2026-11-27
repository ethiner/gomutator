//go:build unix

package proctree

import (
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// setsid した孫はグループの外なので止められない。孫が出力のパイプを握っていても、読み切りの上限で戻る。
func TestRunEscapedGrandchild(t *testing.T) {
	t.Parallel()
	out, err, elapsed, g := runTree(t, "escape", false)
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if elapsed > 30*time.Second {
		t.Errorf("%v かかりました。読み切りの上限で戻っていません", elapsed)
	}
	if g.Gone(t, 0) {
		t.Errorf("setsid した孫(PID %d)が止まっています。テストの前提が崩れています", g.PID())
	}
	if !strings.Contains(out, "child\n") {
		t.Errorf("子の出力が読めていません: %q", out)
	}
}
