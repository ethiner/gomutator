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

// TestRunEscapedGrandchild checks the case of a grandchild that called setsid. It is outside the
// group, so it cannot be killed. Even if it holds the output pipe, the call returns at the drain
// limit.
func TestRunEscapedGrandchild(t *testing.T) {
	t.Parallel()
	out, err, elapsed, g := runTree(t, "escape", false)
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if elapsed > 30*time.Second {
		t.Errorf("took %v; did not return at the drain limit", elapsed)
	}
	if g.Gone(t, 0) {
		t.Errorf("the grandchild that called setsid (PID %d) is gone; the premise of this test no longer holds", g.PID())
	}
	if !strings.Contains(out, "child\n") {
		t.Errorf("the output of the child was not read: %q", out)
	}
}
