//go:build unix

package proctree

import (
	"errors"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
)

// tempVars holds the environment variables that name the temporary directory (os.TempDir).
var tempVars = []string{"TMPDIR"}

// removeLimit is how long to try to remove a temporary directory. Files that are still open do not
// get in the way on Unix, so trying again would not help.
const removeLimit = 0

// tree is the process group led by the child.
type tree struct {
	pgid     int
	canceled *atomic.Bool // set once cmd.Cancel was called
}

// start starts cmd in a new process group. The group is created between fork and exec, so
// grandchildren are always born in it.
func start(cmd *exec.Cmd) (*tree, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	canceled := &atomic.Bool{}
	cmd.Cancel = func() error {
		canceled.Store(true)
		return killGroup(cmd.Process.Pid)
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &tree{pgid: cmd.Process.Pid, canceled: canceled}, nil
}

// killed reports whether the child, which ended with the state s, was killed by cmd.Cancel.
func (t *tree) killed(s *os.ProcessState) bool {
	if s == nil || !t.canceled.Load() {
		return false
	}
	ws, ok := s.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL
}

// stop kills all processes that remain in the group.
func (t *tree) stop() {
	_ = killGroup(t.pgid)
}

func killGroup(pgid int) error {
	err := syscall.Kill(-pgid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
