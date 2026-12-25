//go:build unix

package proctree

import (
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// waitExit waits until the process pid, a child that was not waited for, has exited.
func waitExit(t *testing.T, pid int) {
	t.Helper()
	for i := 0; i < 6000; i++ {
		out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		if err != nil || strings.HasPrefix(strings.TrimSpace(string(out)), "Z") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the process did not exit")
}

// TestRunEscapedGrandchild checks the case of a grandchild that called setsid. It is outside the
// group, so it cannot be killed. Even if it holds the output pipe, the call returns at the drain
// limit.
func TestRunEscapedGrandchild(t *testing.T) {
	t.Parallel()
	out, elapsed, g, err := runTree(t, "escape", false)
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
