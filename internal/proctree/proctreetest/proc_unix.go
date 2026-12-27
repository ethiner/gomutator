//go:build unix

package proctreetest

import (
	"syscall"
	"time"
)

// proc is the grandchild process. PIDs on Unix are assigned in sequence and are not reused soon, so
// only the PID is kept.
type proc struct {
	pid int
}

// open checks the process pid. It sets gone to true if the process no longer exists.
func open(pid int) (p *proc, gone bool, err error) {
	if syscall.Kill(pid, 0) == syscall.ESRCH {
		return nil, true, nil
	}
	return &proc{pid: pid}, false, nil
}

// wait reports whether the process exited within d. A grandchild that lost its parent is reaped by
// init or the like, so it waits a little.
func (p *proc) wait(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if syscall.Kill(p.pid, 0) == syscall.ESRCH {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (p *proc) kill() {
	_ = syscall.Kill(p.pid, syscall.SIGKILL)
}

func (p *proc) close() {}
