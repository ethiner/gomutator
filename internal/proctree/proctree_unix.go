//go:build unix

package proctree

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// tree は、子を先頭にしたプロセスグループです。
type tree struct {
	pgid int
}

// start は、cmd を新しいプロセスグループで起動します。グループは fork と exec のあいだに作られるので、
// 孫は必ず同じグループで生まれます。
func start(cmd *exec.Cmd) (*tree, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		return killGroup(cmd.Process.Pid)
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &tree{pgid: cmd.Process.Pid}, nil
}

// stop は、グループに残ったプロセスを全部止めます。
func (t *tree) stop() {
	killGroup(t.pgid)
}

func killGroup(pgid int) error {
	err := syscall.Kill(-pgid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
