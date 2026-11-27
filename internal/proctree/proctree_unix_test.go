//go:build unix

package proctree

import (
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/proctree/proctreetest"
)

func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// setsid した孫はグループの外なので止められない。孫が出力のパイプを握っていても、読み切りの上限で戻る。
func TestRunEscapedGrandchild(t *testing.T) {
	t.Parallel()
	out, err, elapsed, pid := runTree(t, "escape", time.Minute)
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if elapsed > 30*time.Second {
		t.Errorf("%v かかりました。読み切りの上限で戻っていません", elapsed)
	}
	if proctreetest.Gone(pid, 0) {
		t.Errorf("setsid した孫(PID %d)が止まっています。テストの前提が崩れています", pid)
	}
	if !strings.Contains(out, "child\n") {
		t.Errorf("子の出力が読めていません: %q", out)
	}
}
